package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/xuri/excelize/v2"

	"github.com/xywendz/db-fly/internal/domain"
	"github.com/xywendz/db-fly/internal/platform/audit"
	"github.com/xywendz/db-fly/internal/platform/config"
)

const defaultImportBatchSize = 200

// ImportOptions 控制导入解析与回写方式。DryRun 只生成预览，绝不写库。
type ImportOptions struct {
	Format          string // auto / sql / csv / tsv / xlsx / json
	Sheet           string // xlsx 工作表名，留空取第一个
	HasHeader       bool   // 表格文件首行是否为列名
	BatchSize       int
	Transaction     bool
	DryRun          bool
	AutoCreateTable bool               // 结构化导入时按文件列自动建表（目标表不存在才建）
	Text            string             // 粘贴文本内容；非空时优先于 Path，仅支持 sql/json
	JobID           string             // 一次导入的唯一标识，用于前端过滤事件
	OnProgress      ImportProgressFunc // 仅 SQL 脚本导入使用；nil 表示不需要上报
}

// importSourceLabel 给进度事件与历史记录一个可读的来源名称。
func importSourceLabel(path, text string) string {
	if strings.TrimSpace(text) != "" {
		return "粘贴文本"
	}
	return filepath.Base(path)
}

// ImportProgressStage 描述一次导入进度事件的阶段。
type ImportProgressStage string

const (
	ImportProgressStarted   ImportProgressStage = "started"
	ImportProgressExecuting ImportProgressStage = "executing"
	ImportProgressSucceeded ImportProgressStage = "succeeded"
	ImportProgressFailed    ImportProgressStage = "failed"
)

// ImportProgress 是导入过程中推送给 UI 的状态快照。
// SQL 字段只保留摘要，完整语句仍通过导入历史查看。
type ImportProgress struct {
	JobID     string              `json:"job_id,omitempty"`
	Conn      string              `json:"conn"`
	Format    string              `json:"format"`
	File      string              `json:"file,omitempty"`
	Stage     ImportProgressStage `json:"stage"`
	Index     int                 `json:"index"`
	Total     int                 `json:"total"`
	Applied   int                 `json:"applied"`
	SQL       string              `json:"sql,omitempty"`
	Truncated bool                `json:"truncated,omitempty"`
	Error     string              `json:"error,omitempty"`
}

// ImportProgressFunc 接收导入进度快照。回调不应阻塞或依赖导入结果。
type ImportProgressFunc func(ImportProgress)

// maxImportProgressSQLBytes 限制单条进度事件里回显的 SQL 长度：
// 导入页的「执行历史」逐条滚动显示，太长会拖慢事件推送，完整语句仍保留在导入历史中。
const maxImportProgressSQLBytes = 1000

// ImportOutcome 汇总一次导入。Result.Applied 为实际写入的语句/文档数。
type ImportOutcome struct {
	Format     string            `json:"format"`
	Rows       int               `json:"rows"`
	Statements int               `json:"statements"`
	Preview    []string          `json:"preview,omitempty"`
	Result     domain.EditResult `json:"result"`
}

// ImportFile 把 SQL 脚本或结构化数据文件导入指定连接。
// SQL 走逐条语句执行；CSV/TSV/XLSX/JSON 统一转成 EditInsert 结构化变更，
// 再由各数据库模块生成参数化写入语句或文档命令，避免通用层拼接方言。
func (a *App) ImportFile(ctx context.Context, conn string, ref domain.ObjectRef, path string, opts ImportOptions) (ImportOutcome, error) {
	hasText := strings.TrimSpace(opts.Text) != ""
	if strings.TrimSpace(path) == "" && !hasText {
		return ImportOutcome{}, domain.NewError(domain.CodeValidation, "import", "未指定导入文件或粘贴文本")
	}
	if hasText && opts.Format == "" {
		// 粘贴文本没有文件扩展名可推断，调用方必须显式给出 sql / json。
		opts.Format = "sql"
	}
	format, err := detectImportFormat(path, opts.Format)
	if err != nil {
		return ImportOutcome{}, err
	}
	if hasText && format != "sql" && format != "json" {
		return ImportOutcome{}, domain.NewError(domain.CodeValidation, "import",
			"粘贴文本仅支持 SQL 与 JSON 格式，当前为 %q", format)
	}
	c, err := a.cfgOf(conn)
	if err != nil {
		return ImportOutcome{}, err
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = defaultImportBatchSize
	}
	if format == "sql" {
		return a.importSQL(ctx, conn, ref, path, opts)
	}
	if ref.Name == "" {
		return ImportOutcome{}, domain.NewError(domain.CodeValidation, "import",
			"数据文件导入需要 --table 指定目标表/集合")
	}
	columns, rows, err := a.readTabular(ctx, conn, ref, path, format, opts)
	if err != nil {
		return ImportOutcome{}, err
	}
	// 自动建表：目标表不存在时按文件列推断类型建表；dry-run 只生成预览，不执行 DDL。
	var createPreview []string
	tableExists := true
	if opts.AutoCreateTable {
		createPreview, tableExists, err = a.maybeCreateImportTable(ctx, conn, ref, c, columns, rows, opts.DryRun)
		if err != nil {
			return ImportOutcome{}, err
		}
	}
	// BIT 归一化依赖表结构；dry-run 且目标表尚未建立时跳过（此时本来也不会写库）。
	if c.Kind == domain.KindMySQL && tableExists {
		if err := a.normalizeMySQLBITValues(ctx, conn, ref, rows); err != nil {
			return ImportOutcome{}, err
		}
	}
	// JSON/NDJSON 额外保留原始文档文本，供文档型数据库（如 Elasticsearch）无损回写。
	var rawDocs []string
	if format == "json" {
		if hasText {
			_, raw, perr := parseJSONDocumentsData([]byte(opts.Text))
			if perr != nil {
				return ImportOutcome{}, perr
			}
			rawDocs = raw
		} else if rawDocs, err = readRawJSONDocuments(path); err != nil {
			return ImportOutcome{}, err
		}
		if len(rawDocs) != len(rows) {
			rawDocs = nil
		}
	}
	out := ImportOutcome{Format: format, Rows: len(rows)}
	if len(rows) == 0 {
		return out, domain.NewError(domain.CodeValidation, "import", "文件中没有可导入的数据行")
	}
	edits := make([]domain.RowEdit, 0, len(rows))
	for _, row := range rows {
		edits = append(edits, domain.RowEdit{Kind: domain.EditInsert, Values: row})
	}
	out.Statements = len(edits)
	// executed 收集本次导入实际执行的语句，供历史记录保留可追溯的 SQL。
	executed := make([]string, 0, len(edits))

	if opts.DryRun {
		previews, err := a.PreviewDataEdit(ctx, conn, domain.EditRequest{
			Ref: ref, Edits: edits[:minInt(20, len(edits))],
			Documents: sliceDocuments(rawDocs, 0, minInt(20, len(edits))),
		})
		if err != nil {
			return out, err
		}
		out.Preview = append(createPreview, previews...)
		return out, nil
	}

	// 事务导入：整个文件一次性提交，任一行失败即整体回滚。
	// 仅在用户勾选事务且模块声明了事务能力时启用，否则保持按批提交。
	if opts.Transaction {
		s, sessErr := a.Session(ctx, conn)
		if sessErr != nil {
			return out, sessErr
		}
		if s.Capabilities().Has(domain.CapTransactions) {
			res, err := a.applyDataEdit(ctx, conn, domain.EditRequest{
				Ref: ref, Edits: edits, Transaction: true, Documents: rawDocs,
			}, false)
			executed = append(executed, res.Statements...)
			if err != nil {
				wrapped := fmt.Errorf("导入失败（已整体回滚）: %w", err)
				a.logImport(conn, ref, importSourceLabel(path, opts.Text), out, executed, wrapped)
				return out, wrapped
			}
			out.Result.Applied = res.Applied
			out.Result.Statements = trimStrings(res.Statements, 20)
			a.logImport(conn, ref, importSourceLabel(path, opts.Text), out, executed, nil)
			return out, nil
		}
	}

	for start := 0; start < len(edits); start += opts.BatchSize {
		end := minInt(start+opts.BatchSize, len(edits))
		res, err := a.applyDataEdit(ctx, conn, domain.EditRequest{
			Ref: ref, Edits: edits[start:end], Transaction: opts.Transaction,
			Documents: sliceDocuments(rawDocs, start, end),
		}, false)
		executed = append(executed, res.Statements...)
		if err != nil {
			wrapped := fmt.Errorf("第 %d~%d 行导入失败: %w", start+1, end, err)
			a.logImport(conn, ref, importSourceLabel(path, opts.Text), out, executed, wrapped)
			return out, wrapped
		}
		out.Result.Applied += res.Applied
		room := 20 - len(out.Result.Statements)
		if room > 0 {
			out.Result.Statements = append(out.Result.Statements,
				res.Statements[:minInt(room, len(res.Statements))]...)
		}
	}
	a.logImport(conn, ref, importSourceLabel(path, opts.Text), out, executed, nil)
	return out, nil
}

func (a *App) importSQL(ctx context.Context, conn string, ref domain.ObjectRef, path string, opts ImportOptions) (ImportOutcome, error) {
	var content string
	if strings.TrimSpace(opts.Text) != "" {
		content = opts.Text
	} else {
		b, err := os.ReadFile(path)
		if err != nil {
			return ImportOutcome{}, domain.WrapError(domain.CodeValidation, "import", err, "读取 SQL 文件失败")
		}
		content = string(b)
	}
	statements := SplitStatements(content)
	out := ImportOutcome{Format: "sql", Statements: len(statements)}
	if len(statements) == 0 {
		return out, domain.NewError(domain.CodeValidation, "import", "SQL 文件中没有可执行语句")
	}
	// 未选择目标数据库时，导入脚本必须自带建库 / 建表语句，否则无法确定执行上下文。
	if ref.Database == "" && !sqlHasCreateStatement(statements) {
		return out, domain.NewError(domain.CodeValidation, "import",
			"未选择目标数据库，且 SQL 中不包含 CREATE DATABASE / CREATE TABLE 语句，无法确定执行上下文")
	}
	if opts.DryRun {
		out.Preview = trimStrings(statements, 20)
		return out, nil
	}
	c, err := a.cfgOf(conn)
	if err != nil {
		return ImportOutcome{}, err
	}
	// 只读连接在执行前一次性校验整篇脚本：避免执行到中途才发现写语句。
	if c.ReadOnly {
		for _, stmt := range statements {
			if err := CheckReadOnly(stmt); err != nil {
				return out, err
			}
		}
	}
	s, err := a.Session(ctx, conn)
	if err != nil {
		return ImportOutcome{}, err
	}
	executed := make([]string, 0, len(statements))
	file := importSourceLabel(path, opts.Text)
	report := func(stage ImportProgressStage, index, applied int, stmt string, importErr error) {
		if opts.OnProgress == nil {
			return
		}
		summary, truncated := importProgressSQL(stmt)
		progress := ImportProgress{
			JobID:     opts.JobID,
			Conn:      conn,
			Format:    "sql",
			File:      file,
			Stage:     stage,
			Index:     index,
			Total:     len(statements),
			Applied:   applied,
			SQL:       summary,
			Truncated: truncated,
		}
		if importErr != nil {
			progress.Error = importErr.Error()
		}
		opts.OnProgress(progress)
	}
	report(ImportProgressStarted, 0, 0, "", nil)

	// 事务导入：整篇脚本一个事务，任一条语句失败即整体回滚。
	if runner, ok := s.Query().(domain.TxStatementRunner); ok &&
		opts.Transaction && s.Capabilities().Has(domain.CapTransactions) {
		current := 0
		res, err := runner.ExecInTransaction(ctx, statements, ref.Database,
			func(index int, stmt string) {
				current = index
				// 事务内已执行（尚未提交）的条数即 index-1，UI 可据此显示进度。
				report(ImportProgressExecuting, index, index-1, stmt, nil)
			})
		executed = append(executed, res.Statements...)
		if err != nil {
			failed := current
			if failed <= 0 {
				failed = len(executed) + 1
			}
			wrapped := fmt.Errorf("第 %d 条语句执行失败（已整体回滚）: %w", failed, err)
			report(ImportProgressFailed, failed, 0, statementAt(statements, failed), wrapped)
			a.logImport(conn, ref, importSourceLabel(path, opts.Text), out, executed, wrapped)
			return out, wrapped
		}
		out.Result.Applied = res.Applied
		out.Result.Statements = trimStrings(res.Statements, 20)
		report(ImportProgressSucceeded, len(statements), res.Applied, "", nil)
		a.logImport(conn, ref, importSourceLabel(path, opts.Text), out, executed, nil)
		return out, nil
	}

	// 逐条自动提交：模块不支持事务，或用户显式关闭了事务。
	for i, stmt := range statements {
		// 在真正写入数据库之前上报，UI 看到的就是“当前正在执行”的语句。
		report(ImportProgressExecuting, i+1, out.Result.Applied, stmt, nil)
		res, err := a.execStatement(ctx, conn, stmt, ref.Database, false)
		executed = append(executed, stmt)
		if err != nil {
			wrapped := fmt.Errorf("第 %d 条语句执行失败: %w", i+1, err)
			report(ImportProgressFailed, i+1, out.Result.Applied, stmt, wrapped)
			a.logImport(conn, ref, importSourceLabel(path, opts.Text), out, executed, wrapped)
			return out, wrapped
		}
		out.Result.Applied++
		if len(out.Result.Statements) < 20 {
			out.Result.Statements = append(out.Result.Statements, res.Statement)
		}
	}
	report(ImportProgressSucceeded, len(statements), out.Result.Applied, "", nil)
	a.logImport(conn, ref, importSourceLabel(path, opts.Text), out, executed, nil)
	return out, nil
}

// statementAt 返回第 index 条语句（1 起）；越界时返回空串，供失败事件回显。
func statementAt(statements []string, index int) string {
	if index <= 0 || index > len(statements) {
		return ""
	}
	return statements[index-1]
}

// logImport 记录导入的审计与历史。历史里保存实际执行的语句文本（按上限裁剪），
// 而不是一句「导入 xxx.csv」的描述，保证导入操作同样可以回看与重放。
func (a *App) logImport(conn string, ref domain.ObjectRef, source string, out ImportOutcome, statements []string, importErr error) {
	c, err := a.cfgOf(conn)
	if err != nil {
		return
	}
	a.Audit.Log(audit.Entry{
		Connection: c.Name, Kind: string(c.Kind), Action: "import",
		Statement: source + " (" + out.Format + ")", Rows: int64(out.Result.Applied),
		OK: importErr == nil, Error: errorText(importErr),
	})
	if len(statements) == 0 {
		statements = out.Result.Statements
	}
	text := joinStatements(statements)
	// 结构化文件导入的语句来自模块生成，补一行来源注释便于区分同名数据；
	// SQL 脚本本身可能已带注释，直接使用原文。
	if text != "" && out.Format != "sql" {
		text = fmt.Sprintf("-- 导入 %s → %s（%s，%d 行）\n%s",
			source, ref.String(), out.Format, out.Result.Applied, text)
	}
	a.recordHistory(config.QueryHistoryEntry{
		Connection: c.Name, Kind: string(c.Kind), Action: "import",
		Database: ref.Database, Language: string(languageOfKind(c.Kind)),
		Text: text, Rows: int64(out.Result.Applied),
		OK: importErr == nil, Error: errorText(importErr),
	})
}

func detectImportFormat(path, format string) (string, error) {
	if format != "" && format != "auto" {
		switch format {
		case "sql", "csv", "tsv", "xlsx", "json":
			return format, nil
		default:
			return "", domain.NewError(domain.CodeValidation, "import",
				"不支持的导入格式 %q（可用 auto/sql/csv/tsv/xlsx/json）", format)
		}
	}
	switch strings.ToLower(strings.TrimPrefix(filepath.Ext(path), ".")) {
	case "sql":
		return "sql", nil
	case "csv":
		return "csv", nil
	case "tsv", "txt":
		return "tsv", nil
	case "xlsx", "xlsm":
		return "xlsx", nil
	case "json", "jsonl", "ndjson":
		return "json", nil
	default:
		return "", domain.NewError(domain.CodeValidation, "import",
			"无法从扩展名推断导入格式，请用 --format 显式指定")
	}
}

// maybeCreateImportTable 在自动建表开启且目标对象不存在时，按文件列生成并执行建表脚本。
// 返回 (建表语句预览, 目标对象是否已存在, error)；dry-run 只返回预览，不执行 DDL。
func (a *App) maybeCreateImportTable(ctx context.Context, conn string, ref domain.ObjectRef, c domain.ConnectionConfig,
	columns []string, rows []map[string]*string, dryRun bool,
) ([]string, bool, error) {
	s, err := a.Session(ctx, conn)
	if err != nil {
		return nil, false, err
	}
	if !c.Kind.IsRelational() {
		return nil, false, domain.NewError(domain.CodeUnsupported, "import",
			"%s 不支持按列自动建表，请先在目标库创建好对象", c.Kind)
	}
	if !s.Capabilities().Has(domain.CapCreateTable) {
		return nil, false, domain.NewError(domain.CodeUnsupported, "import",
			"当前连接未声明建表能力，无法自动建表")
	}
	if _, err := s.Metadata().Describe(ctx, ref); err == nil {
		// 对象已存在：不覆盖结构，直接导入。
		return nil, true, nil
	}
	if c.ReadOnly {
		return nil, false, domain.NewError(domain.CodeReadOnly, "import", "只读连接禁止自动建表")
	}
	def := domain.TableDefinition{Ref: ref, Columns: inferImportColumns(columns, rows), IfNotExists: true}
	script, err := s.Schema().CreateTableScript(ctx, def)
	if err != nil {
		return nil, false, domain.WrapError(domain.CodeValidation, "import", err, "根据文件列生成建表脚本失败")
	}
	if dryRun {
		return script.Statements, false, nil
	}
	if _, err := a.ApplyScript(ctx, conn, script); err != nil {
		return nil, false, domain.WrapError(domain.CodeConnection, "import", err, "自动建表失败")
	}
	return script.Statements, false, nil
}

// inferImportColumns 根据列名与样本行推断列类型。样本里只要出现非数值就归为文本，
// 数值列优先整数、其次小数；无法判断的列一律 VARCHAR(255)，保证默认值对所有方言可用。
func inferImportColumns(columns []string, rows []map[string]*string) []domain.ColumnSpec {
	out := make([]domain.ColumnSpec, 0, len(columns))
	for _, name := range columns {
		typ := inferImportColumnType(name, rows)
		out = append(out, domain.ColumnSpec{Name: name, Type: typ, Nullable: true})
	}
	return out
}

func inferImportColumnType(name string, rows []map[string]*string) string {
	const sampleLimit = 200
	ints, decimals := true, true
	seen := false
	for i, row := range rows {
		if i >= sampleLimit {
			break
		}
		vp := row[name]
		if vp == nil || strings.TrimSpace(*vp) == "" {
			continue
		}
		seen = true
		text := strings.TrimSpace(*vp)
		if _, err := strconv.ParseInt(text, 10, 64); err != nil {
			ints = false
			if _, err := strconv.ParseFloat(text, 64); err != nil {
				decimals = false
			}
		}
		if !ints && !decimals {
			return "VARCHAR(255)"
		}
	}
	if !seen {
		return "VARCHAR(255)"
	}
	if ints {
		return "INTEGER"
	}
	if decimals {
		return "DECIMAL(18, 4)"
	}
	return "VARCHAR(255)"
}

func (a *App) readTabular(ctx context.Context, conn string, ref domain.ObjectRef, path, format string, opts ImportOptions) ([]string, []map[string]*string, error) {
	if format == "json" {
		if strings.TrimSpace(opts.Text) != "" {
			documents, _, err := parseJSONDocumentsData([]byte(opts.Text))
			if err != nil {
				return nil, nil, err
			}
			return documentsToRows(documents)
		}
		return readJSONRecords(path)
	}
	var records [][]string
	var err error
	switch format {
	case "csv", "tsv":
		records, err = readDelimited(path, format)
	case "xlsx":
		records, err = readXLSX(path, opts.Sheet)
	}
	if err != nil {
		return nil, nil, err
	}
	if len(records) == 0 {
		return nil, nil, domain.NewError(domain.CodeValidation, "import", "文件为空")
	}
	columns := records[0]
	start := 1
	if opts.HasHeader {
		columns, err = normalizeColumns(columns)
	} else {
		columns, err = a.tableColumns(ctx, conn, ref)
		start = 0
	}
	if err != nil {
		return nil, nil, err
	}
	rows := make([]map[string]*string, 0, len(records)-start)
	for _, record := range records[start:] {
		if isEmptyRecord(record) {
			continue
		}
		row := make(map[string]*string, len(columns))
		for i, col := range columns {
			if i >= len(record) {
				break
			}
			value := record[i]
			row[col] = &value
		}
		if len(row) > 0 {
			rows = append(rows, row)
		}
	}
	return columns, rows, nil
}

// normalizeMySQLBITValues 按目标列类型把导入文本归一为十进制 BIT 值，
// 同时接受十进制、0x 十六进制与 0b 二进制输入；NULL/空串保持原样。
func (a *App) normalizeMySQLBITValues(ctx context.Context, conn string, ref domain.ObjectRef, rows []map[string]*string) error {
	if len(rows) == 0 {
		return nil
	}
	s, err := a.Session(ctx, conn)
	if err != nil {
		return err
	}
	schema, err := s.Metadata().Describe(ctx, ref)
	if err != nil {
		return domain.WrapError(domain.CodeValidation, "import", err, "读取表结构失败，无法解析 BIT 列")
	}
	bits := make(map[string]bool)
	for _, col := range schema.Columns {
		if domain.IsBITType(col.DataType) || domain.IsBITType(col.RawType) {
			bits[col.Name] = true
		}
	}
	if len(bits) == 0 {
		return nil
	}
	for _, row := range rows {
		for name, vp := range row {
			if !bits[name] || vp == nil || strings.TrimSpace(*vp) == "" {
				continue
			}
			v, perr := domain.ParseBIT(*vp)
			if perr != nil {
				return domain.WrapError(domain.CodeValidation, "import", perr, "列 %s 的 BIT 值 %q 无效", name, *vp)
			}
			text := strconv.FormatUint(v, 10)
			row[name] = &text
		}
	}
	return nil
}

func (a *App) tableColumns(ctx context.Context, conn string, ref domain.ObjectRef) ([]string, error) {
	s, err := a.Session(ctx, conn)
	if err != nil {
		return nil, err
	}
	schema, err := s.Metadata().Describe(ctx, ref)
	if err != nil {
		return nil, domain.WrapError(domain.CodeValidation, "import", err,
			"读取表结构失败，请改用带表头的文件")
	}
	cols := make([]string, 0, len(schema.Columns))
	for _, col := range schema.Columns {
		cols = append(cols, col.Name)
	}
	if len(cols) == 0 {
		return nil, domain.NewError(domain.CodeValidation, "import",
			"目标对象没有可用列，请改用带表头的文件")
	}
	return cols, nil
}

func normalizeColumns(raw []string) ([]string, error) {
	seen := make(map[string]bool, len(raw))
	cols := make([]string, 0, len(raw))
	for i, name := range raw {
		name = strings.TrimSpace(strings.TrimPrefix(name, "\ufeff"))
		if name == "" {
			return nil, domain.NewError(domain.CodeValidation, "import", "第 %d 列列名为空", i+1)
		}
		if seen[name] {
			return nil, domain.NewError(domain.CodeValidation, "import", "列名 %q 重复", name)
		}
		seen[name] = true
		cols = append(cols, name)
	}
	if len(cols) == 0 {
		return nil, domain.NewError(domain.CodeValidation, "import", "没有可导入的列")
	}
	return cols, nil
}

func readDelimited(path, format string) ([][]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, domain.WrapError(domain.CodeValidation, "import", err, "打开文件失败")
	}
	defer f.Close()
	r := csv.NewReader(f)
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	if format == "tsv" {
		r.Comma = '\t'
	}
	records, err := r.ReadAll()
	if err != nil {
		return nil, domain.WrapError(domain.CodeValidation, "import", err, "解析表格文件失败")
	}
	return records, nil
}

func readXLSX(path, sheet string) ([][]string, error) {
	book, err := excelize.OpenFile(path)
	if err != nil {
		return nil, domain.WrapError(domain.CodeValidation, "import", err, "打开 Excel 文件失败")
	}
	defer func() { _ = book.Close() }()
	sheets := book.GetSheetList()
	if len(sheets) == 0 {
		return nil, domain.NewError(domain.CodeValidation, "import", "工作簿中没有工作表")
	}
	if sheet == "" {
		sheet = sheets[0]
	} else {
		found := false
		for _, name := range sheets {
			if name == sheet {
				found = true
				break
			}
		}
		if !found {
			return nil, domain.NewError(domain.CodeValidation, "import",
				"工作表 %q 不存在（可用: %s）", sheet, strings.Join(sheets, ", "))
		}
	}
	records, err := book.GetRows(sheet)
	if err != nil {
		return nil, domain.WrapError(domain.CodeValidation, "import", err, "读取工作表失败")
	}
	return records, nil
}

// parseJSONDocuments 接受 JSON 对象数组、单个对象或 NDJSON（每行一个对象），
// 同时返回每个文档的原样 JSON 文本，二者一一对应。
func parseJSONDocuments(path string) ([]map[string]any, []string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, domain.WrapError(domain.CodeValidation, "import", err, "读取 JSON 文件失败")
	}
	return parseJSONDocumentsData(b)
}

// parseJSONDocumentsData 是 parseJSONDocuments 的内容版，供粘贴文本复用同一套解析逻辑。
func parseJSONDocumentsData(b []byte) ([]map[string]any, []string, error) {
	data := bytes.TrimSpace(b)
	if len(data) == 0 {
		return nil, nil, domain.NewError(domain.CodeValidation, "import", "JSON 文件为空")
	}
	var documents []map[string]any
	var raw []string
	if data[0] == '[' {
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		if err := dec.Decode(&documents); err != nil {
			return nil, nil, domain.WrapError(domain.CodeValidation, "import", err, "解析 JSON 数组失败")
		}
		for _, doc := range documents {
			line, err := json.Marshal(doc)
			if err != nil {
				return nil, nil, domain.WrapError(domain.CodeValidation, "import", err, "序列化 JSON 文档失败")
			}
			raw = append(raw, string(line))
		}
	} else {
		scanner := bufio.NewScanner(bytes.NewReader(data))
		scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
		for scanner.Scan() {
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) == 0 || line[0] == '#' {
				continue
			}
			dec := json.NewDecoder(bytes.NewReader(line))
			dec.UseNumber()
			var doc map[string]any
			if err := dec.Decode(&doc); err != nil {
				return nil, nil, domain.WrapError(domain.CodeValidation, "import", err,
					"解析 JSON 对象失败（第 %d 行）", len(documents)+1)
			}
			documents = append(documents, doc)
			raw = append(raw, string(line))
		}
		if err := scanner.Err(); err != nil {
			return nil, nil, domain.WrapError(domain.CodeValidation, "import", err, "读取 JSON 文件失败")
		}
	}
	return documents, raw, nil
}

func readJSONRecords(path string) ([]string, []map[string]*string, error) {
	documents, _, err := parseJSONDocuments(path)
	if err != nil {
		return nil, nil, err
	}
	return documentsToRows(documents)
}

// readRawJSONDocuments 返回每个文档的原始 JSON 文本（文档型导入的无损通道）。
func readRawJSONDocuments(path string) ([]string, error) {
	_, raw, err := parseJSONDocuments(path)
	return raw, err
}

func sliceDocuments(docs []string, start, end int) []string {
	if len(docs) == 0 {
		return nil
	}
	if start >= len(docs) {
		return nil
	}
	if end > len(docs) {
		end = len(docs)
	}
	if start >= end {
		return nil
	}
	return docs[start:end]
}

func documentsToRows(documents []map[string]any) ([]string, []map[string]*string, error) {
	seen := make(map[string]bool)
	columns := make([]string, 0)
	for _, doc := range documents {
		for key := range doc {
			if !seen[key] {
				seen[key] = true
				columns = append(columns, key)
			}
		}
	}
	sort.Strings(columns)
	if len(columns) == 0 {
		return nil, nil, domain.NewError(domain.CodeValidation, "import", "JSON 文档中没有字段")
	}
	rows := make([]map[string]*string, 0, len(documents))
	for _, doc := range documents {
		row := make(map[string]*string, len(doc))
		for key, value := range doc {
			row[key] = jsonCell(value)
		}
		rows = append(rows, row)
	}
	return columns, rows, nil
}

func jsonCell(v any) *string {
	switch value := v.(type) {
	case nil:
		return nil
	case string:
		s := value
		return &s
	case json.Number:
		s := value.String()
		return &s
	case bool:
		s := strconv.FormatBool(value)
		return &s
	default:
		b, err := json.Marshal(value)
		if err != nil {
			s := fmt.Sprint(value)
			return &s
		}
		s := string(b)
		return &s
	}
}

func isEmptyRecord(record []string) bool {
	for _, cell := range record {
		if strings.TrimSpace(cell) != "" {
			return false
		}
	}
	return true
}

// importProgressSQL 生成适合事件推送的 UTF-8 安全 SQL 摘要。
func importProgressSQL(stmt string) (string, bool) {
	stmt = strings.TrimSpace(stmt)
	if len(stmt) <= maxImportProgressSQLBytes {
		return stmt, false
	}
	return truncateUTF8(stmt, maxImportProgressSQLBytes) + "…", true
}

func trimStrings(in []string, n int) []string {
	out := make([]string, minInt(n, len(in)))
	copy(out, in[:len(out)])
	return out
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

var (
	reCreateTable = regexp.MustCompile(`(?i)^\s*CREATE\s+(?:TEMPORARY\s+|GLOBAL\s+TEMPORARY\s+)?TABLE\b`)
	reCreateDB    = regexp.MustCompile(`(?i)^\s*CREATE\s+(?:DATABASE|SCHEMA)\b`)
)

// sqlHasCreateStatement 判断语句集合中是否包含建库 / 建表语句（CREATE DATABASE / SCHEMA / TABLE）。
func sqlHasCreateStatement(statements []string) bool {
	for _, s := range statements {
		if reCreateDB.MatchString(s) || reCreateTable.MatchString(s) {
			return true
		}
	}
	return false
}
