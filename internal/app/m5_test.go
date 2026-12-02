package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xywendz/db-fly/internal/domain"
	"github.com/xywendz/db-fly/internal/platform/config"
)

// 通过嵌入 domain 接口，只实现被测用例真正调用的方法。
type testDataEditor struct {
	domain.DataEditor
	applied []domain.EditRequest
}

func (e *testDataEditor) Preview(context.Context, domain.EditRequest) ([]string, error) {
	return []string{"UPDATE `db`.`t` SET `a` = 'x' WHERE `id` = '1';"}, nil
}

func (e *testDataEditor) Apply(_ context.Context, req domain.EditRequest) (domain.EditResult, error) {
	e.applied = append(e.applied, req)
	return domain.EditResult{
		Applied:    len(req.Edits),
		Statements: []string{"UPDATE `db`.`t` SET `a` = 'x' WHERE `id` = '1';"},
	}, nil
}

type recordingQueryExecutor struct {
	domain.QueryExecutor
	statements []string
	failAt     int
	err        error
}

func (e *recordingQueryExecutor) Exec(_ context.Context, statement, _ string) (domain.ExecResult, error) {
	e.statements = append(e.statements, statement)
	if e.failAt == len(e.statements) {
		return domain.ExecResult{}, e.err
	}
	return domain.ExecResult{Statement: statement, RowsAffected: 1}, nil
}

type testMetadata struct {
	domain.MetadataBrowser
	schema domain.TableSchema
	err    error
}

func (m *testMetadata) Describe(context.Context, domain.ObjectRef) (domain.TableSchema, error) {
	return m.schema, m.err
}

type testSession struct {
	domain.Session
	caps   domain.CapabilitySet
	data   domain.DataEditor
	meta   domain.MetadataBrowser
	schema domain.SchemaEditor
	query  domain.QueryExecutor
}

func (s *testSession) Capabilities() domain.CapabilitySet { return s.caps }
func (s *testSession) Data() domain.DataEditor            { return s.data }
func (s *testSession) Metadata() domain.MetadataBrowser   { return s.meta }
func (s *testSession) Schema() domain.SchemaEditor        { return s.schema }
func (s *testSession) Query() domain.QueryExecutor        { return s.query }

func editCaps() domain.CapabilitySet {
	return domain.CapabilitySet{
		domain.CapSQL: true, domain.CapExplain: true, domain.CapDataEdit: true,
	}
}

func newM5App(t *testing.T) (*App, domain.ConnectionConfig) {
	t.Helper()
	store, err := config.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	conn := domain.ConnectionConfig{
		ID: "conn-test", Name: "test", Kind: domain.KindMySQL,
		Host: "127.0.0.1", Port: 3306, Database: "db", TimeoutSec: 5,
	}
	cfg, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Connections = append(cfg.Connections, conn)
	if err := store.Save(cfg); err != nil {
		t.Fatal(err)
	}
	return New(store, nil, nil), conn
}

func strPtr(s string) *string { return &s }

func sampleEditRequest() domain.EditRequest {
	return domain.EditRequest{
		Ref: domain.ObjectRef{Database: "db", Name: "t"},
		Edits: []domain.RowEdit{{
			Kind:   domain.EditUpdate,
			Key:    map[string]*string{"id": strPtr("1")},
			Values: map[string]*string{"a": strPtr("x")},
		}},
	}
}

func TestDataEditUseCases(t *testing.T) {
	ctx := context.Background()
	a, conn := newM5App(t)
	editor := &testDataEditor{}
	a.sessions[conn.ID] = &testSession{caps: editCaps(), data: editor, meta: &testMetadata{}}
	req := sampleEditRequest()

	previews, err := a.PreviewDataEdit(ctx, conn.Name, req)
	if err != nil || len(previews) != 1 {
		t.Fatalf("预览失败: %v / %#v", err, previews)
	}
	if len(editor.applied) != 0 {
		t.Fatal("预览不应写入数据")
	}

	result, err := a.ApplyDataEdit(ctx, conn.Name, req)
	if err != nil || result.Applied != 1 {
		t.Fatalf("回写失败: %v / %+v", err, result)
	}
	if len(editor.applied) != 1 || editor.applied[0].Ref.Name != "t" {
		t.Fatalf("请求未正确透传到模块: %+v", editor.applied)
	}

	if _, err := a.PreviewDataEdit(ctx, conn.Name, domain.EditRequest{}); !domain.IsCode(err, domain.CodeValidation) {
		t.Fatalf("空请求应被校验拦截: %v", err)
	}

	cfg, err := a.Config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Connections[0].ReadOnly = true
	if err := a.Config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := a.ApplyDataEdit(ctx, conn.Name, req); !domain.IsCode(err, domain.CodeReadOnly) {
		t.Fatalf("只读连接应拒绝回写: %v", err)
	}

	a.sessions[conn.ID] = &testSession{
		caps: domain.CapabilitySet{}, data: editor, meta: &testMetadata{},
	}
	if _, err := a.PreviewDataEdit(ctx, conn.Name, req); !domain.IsCode(err, domain.CodeUnsupported) {
		t.Fatalf("未声明能力的模块应拒绝编辑: %v", err)
	}
}

func TestTableKeyColumns(t *testing.T) {
	ctx := context.Background()
	a, conn := newM5App(t)
	ref := domain.ObjectRef{Database: "db", Name: "t"}
	meta := &testMetadata{schema: domain.TableSchema{
		Columns: []domain.ColumnInfo{{Name: "id", PrimaryKey: true}, {Name: "name"}},
	}}
	a.sessions[conn.ID] = &testSession{caps: editCaps(), data: &testDataEditor{}, meta: meta}

	keys, err := a.TableKeyColumns(ctx, conn.Name, ref)
	if err != nil || len(keys) != 1 || keys[0] != "id" {
		t.Fatalf("主键推断错误: %v / %#v", err, keys)
	}

	meta.schema = domain.TableSchema{
		Columns: []domain.ColumnInfo{{Name: "email"}},
		Indexes: []domain.IndexInfo{{Name: "uq_email", Unique: true, Columns: []string{"email"}}},
	}
	keys, err = a.TableKeyColumns(ctx, conn.Name, ref)
	if err != nil || len(keys) != 1 || keys[0] != "email" {
		t.Fatalf("唯一索引回退错误: %v / %#v", err, keys)
	}

	meta.err = fmt.Errorf("metadata unavailable")
	a.sessions[conn.ID] = &testSession{
		caps: domain.CapabilitySet{domain.CapJSONTree: true},
		data: &testDataEditor{}, meta: meta,
	}
	keys, err = a.TableKeyColumns(ctx, conn.Name, ref)
	if err != nil || len(keys) != 1 || keys[0] != "_id" {
		t.Fatalf("文档型 _id 回退错误: %v / %#v", err, keys)
	}

	a.sessions[conn.ID] = &testSession{
		caps: domain.CapabilitySet{}, data: &testDataEditor{}, meta: meta,
	}
	if _, err := a.TableKeyColumns(ctx, conn.Name, ref); !domain.IsCode(err, domain.CodeValidation) {
		t.Fatalf("无键列时应要求显式指定: %v", err)
	}
}

func TestImportFormatDetectionAndParsers(t *testing.T) {
	cases := map[string]string{
		"a.sql": "sql", "b.csv": "csv", "c.tsv": "tsv",
		"d.xlsx": "xlsx", "e.json": "json", "f.ndjson": "json",
	}
	for path, want := range cases {
		got, err := detectImportFormat(path, "")
		if err != nil || got != want {
			t.Errorf("%s 推断为 %q (err=%v), 期望 %q", path, got, err, want)
		}
	}
	if _, err := detectImportFormat("x.bin", ""); err == nil {
		t.Error("未知扩展名应报错")
	}
	if _, err := detectImportFormat("x.bin", "yaml"); err == nil {
		t.Error("非法格式应报错")
	}
	if got, err := detectImportFormat("x.bin", "csv"); err != nil || got != "csv" {
		t.Errorf("显式格式未生效: %q / %v", got, err)
	}

	cols, err := normalizeColumns([]string{"\ufeffid", " name "})
	if err != nil || len(cols) != 2 || cols[0] != "id" || cols[1] != "name" {
		t.Fatalf("列名归一化错误: %#v / %v", cols, err)
	}
	if _, err := normalizeColumns([]string{"id", "id"}); err == nil {
		t.Error("重复列名应报错")
	}

	dir := t.TempDir()
	csvPath := filepath.Join(dir, "data.csv")
	if err := os.WriteFile(csvPath, []byte("id,name\n1,alice\n2,\"bo,b\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	records, err := readDelimited(csvPath, "csv")
	if err != nil || len(records) != 3 || records[2][1] != "bo,b" {
		t.Fatalf("CSV 解析错误: %#v / %v", records, err)
	}

	jsonPath := filepath.Join(dir, "data.json")
	if err := os.WriteFile(jsonPath,
		[]byte(`[{"id":1,"name":"a","extra":null},{"id":2,"active":true}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	columns, rows, err := readJSONRecords(jsonPath)
	if err != nil || len(rows) != 2 || len(columns) != 4 {
		t.Fatalf("JSON 数组解析错误: %#v / %d / %v", columns, len(rows), err)
	}
	if rows[0]["id"] == nil || *rows[0]["id"] != "1" || rows[0]["extra"] != nil {
		t.Errorf("JSON 单元格转换错误: %#v", rows[0])
	}

	ndjsonPath := filepath.Join(dir, "data.ndjson")
	if err := os.WriteFile(ndjsonPath, []byte("{\"a\":1}\n\n{\"a\":2}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, rows, err = readJSONRecords(ndjsonPath)
	if err != nil || len(rows) != 2 {
		t.Fatalf("NDJSON 解析错误: %d 行 / %v", len(rows), err)
	}
}

func TestImportFileDryRunAndApply(t *testing.T) {
	ctx := context.Background()
	a, conn := newM5App(t)
	editor := &testDataEditor{}
	a.sessions[conn.ID] = &testSession{caps: editCaps(), data: editor, meta: &testMetadata{}}
	ref := domain.ObjectRef{Database: "db", Name: "t"}
	dir := t.TempDir()

	csvPath := filepath.Join(dir, "rows.csv")
	if err := os.WriteFile(csvPath, []byte("id,name\n1,alice\n2,bob\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dry, err := a.ImportFile(ctx, conn.Name, ref, csvPath,
		ImportOptions{HasHeader: true, DryRun: true, BatchSize: 1})
	if err != nil || dry.Rows != 2 || len(dry.Preview) == 0 {
		t.Fatalf("导入预览失败: %+v / %v", dry, err)
	}
	if len(editor.applied) != 0 {
		t.Fatal("dry-run 不应写入数据")
	}

	real, err := a.ImportFile(ctx, conn.Name, ref, csvPath,
		ImportOptions{HasHeader: true, BatchSize: 1, Transaction: true})
	if err != nil || real.Result.Applied != 2 {
		t.Fatalf("导入回写失败: %+v / %v", real, err)
	}
	if len(editor.applied) != 2 || !editor.applied[0].Transaction {
		t.Fatalf("分批与事务参数未透传: %+v", editor.applied)
	}
	for _, req := range editor.applied {
		if len(req.Edits) != 1 || req.Edits[0].Kind != domain.EditInsert {
			t.Fatalf("导入应生成参数化插入: %+v", req)
		}
	}
	history, err := a.ListHistory(0)
	if err != nil || len(history) != 1 || history[0].Action != "import" {
		t.Fatalf("导入未写入历史: %+v / %v", history, err)
	}

	sqlPath := filepath.Join(dir, "script.sql")
	if err := os.WriteFile(sqlPath,
		[]byte("INSERT INTO t VALUES (1);\n-- 注释\nINSERT INTO t VALUES (2);\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sqlDry, err := a.ImportFile(ctx, conn.Name, ref, sqlPath, ImportOptions{DryRun: true})
	if err != nil || sqlDry.Format != "sql" || sqlDry.Statements != 2 || len(sqlDry.Preview) != 2 {
		t.Fatalf("SQL 导入预览失败: %+v / %v", sqlDry, err)
	}
}

func TestImportFileSQLProgress(t *testing.T) {
	ctx := context.Background()
	a, conn := newM5App(t)
	exec := &recordingQueryExecutor{}
	a.sessions[conn.ID] = &testSession{caps: editCaps(), query: exec}
	path := filepath.Join(t.TempDir(), "script.sql")
	script := "INSERT INTO t VALUES (1);\nINSERT INTO t VALUES ('" +
		strings.Repeat("x", maxImportProgressSQLBytes+40) + "');\n"
	if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}

	var progresses []ImportProgress
	out, err := a.ImportFile(ctx, conn.Name, domain.ObjectRef{Database: "db"}, path, ImportOptions{
		JobID: "job-1",
		OnProgress: func(p ImportProgress) {
			progresses = append(progresses, p)
		},
	})
	if err != nil || out.Result.Applied != 2 || len(exec.statements) != 2 {
		t.Fatalf("SQL 导入失败: %+v / %v", out, err)
	}
	wantStages := []ImportProgressStage{
		ImportProgressStarted, ImportProgressExecuting,
		ImportProgressExecuting, ImportProgressSucceeded,
	}
	if len(progresses) != len(wantStages) {
		t.Fatalf("进度事件数量错误: got %d, want %d", len(progresses), len(wantStages))
	}
	for i, want := range wantStages {
		if progresses[i].Stage != want {
			t.Fatalf("第 %d 个事件阶段错误: got %s, want %s", i, progresses[i].Stage, want)
		}
		if progresses[i].JobID != "job-1" || progresses[i].Conn != conn.Name || progresses[i].File != "script.sql" {
			t.Fatalf("第 %d 个事件缺少关联信息: %+v", i, progresses[i])
		}
		if progresses[i].Total != 2 {
			t.Fatalf("第 %d 个事件总数错误: %+v", i, progresses[i])
		}
	}
	if first := progresses[1]; first.Index != 1 || first.Applied != 0 || first.SQL != "INSERT INTO t VALUES (1)" || first.Truncated {
		t.Fatalf("首条执行事件错误: %+v", first)
	}
	if second := progresses[2]; second.Index != 2 || second.Applied != 1 || !second.Truncated {
		t.Fatalf("第二条执行事件错误: %+v", second)
	}
	if !strings.HasSuffix(progresses[2].SQL, "…") || len([]rune(progresses[2].SQL)) != maxImportProgressSQLBytes+1 {
		t.Fatalf("SQL 摘要截断错误: %q", progresses[2].SQL)
	}
	if last := progresses[3]; last.Index != 2 || last.Applied != 2 || last.SQL != "" {
		t.Fatalf("完成事件错误: %+v", last)
	}

	progressCount := 0
	dry, err := a.ImportFile(ctx, conn.Name, domain.ObjectRef{Database: "db"}, path, ImportOptions{
		DryRun:     true,
		OnProgress: func(ImportProgress) { progressCount++ },
	})
	if err != nil || len(dry.Preview) != 2 || progressCount != 0 {
		t.Fatalf("预览不应上报执行进度: %+v / %v / %d", dry, err, progressCount)
	}

	failingApp, failingConn := newM5App(t)
	failExec := &recordingQueryExecutor{failAt: 2, err: fmt.Errorf("boom")}
	failingApp.sessions[failingConn.ID] = &testSession{caps: editCaps(), query: failExec}
	var failed []ImportProgress
	_, err = failingApp.ImportFile(ctx, failingConn.Name, domain.ObjectRef{Database: "db"}, path, ImportOptions{
		JobID: "job-2",
		OnProgress: func(p ImportProgress) {
			failed = append(failed, p)
		},
	})
	if err == nil || !strings.Contains(err.Error(), "第 2 条语句执行失败") {
		t.Fatalf("预期第二条语句失败，得到 %v", err)
	}
	if len(failed) != 4 || failed[3].Stage != ImportProgressFailed || failed[3].Index != 2 || failed[3].Applied != 1 {
		t.Fatalf("失败事件错误: %+v", failed)
	}
	if !strings.Contains(failed[3].Error, "第 2 条语句执行失败") || !strings.Contains(failed[3].SQL, "INSERT INTO t VALUES") {
		t.Fatalf("失败事件缺少错误或 SQL 摘要: %+v", failed[3])
	}
}

func TestHistoryFavoritesAndPreferences(t *testing.T) {
	a, _ := newM5App(t)
	saved, err := a.SaveSavedQuery(config.SavedQuery{Name: "daily", Text: "SELECT 1", Connection: "test"})
	if err != nil || saved.ID == "" || saved.Language != string(domain.LangSQL) {
		t.Fatalf("保存收藏失败: %+v / %v", saved, err)
	}
	if _, err := a.SaveSavedQuery(config.SavedQuery{Name: "daily", Text: "SELECT 2"}); !domain.IsCode(err, domain.CodeValidation) {
		t.Fatalf("同名收藏应被拒绝: %v", err)
	}
	if _, err := a.SaveSavedQuery(config.SavedQuery{ID: saved.ID, Name: "renamed", Text: "SELECT 3"}); err != nil {
		t.Fatal(err)
	}
	list, err := a.ListSavedQueries()
	if err != nil || len(list) != 1 || list[0].Name != "renamed" {
		t.Fatalf("收藏更新失败: %+v / %v", list, err)
	}
	if err := a.DeleteSavedQuery(saved.ID); err != nil {
		t.Fatal(err)
	}
	if err := a.DeleteSavedQuery("missing"); !domain.IsCode(err, domain.CodeNotFound) {
		t.Fatalf("删除不存在的收藏应报 NotFound: %v", err)
	}

	for i := 0; i < 5; i++ {
		a.recordHistory(config.QueryHistoryEntry{
			Action: "query", Text: fmt.Sprintf("SELECT %d", i), OK: true,
		})
	}
	history, err := a.ListHistory(3)
	if err != nil || len(history) != 3 || history[0].Text != "SELECT 4" {
		t.Fatalf("历史顺序/上限错误: %+v / %v", history, err)
	}
	configBytes, err := os.ReadFile(a.Config.Path())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(configBytes), "query_history") {
		t.Fatal("查询历史不应写入 config.json")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(a.Config.Path()), "history.json")); err != nil {
		t.Fatalf("独立历史文件未创建: %v", err)
	}
	if err := a.ClearHistory(); err != nil {
		t.Fatal(err)
	}
	history, _ = a.ListHistory(0)
	if len(history) != 0 {
		t.Fatal("历史未被清空")
	}

	prefs, err := a.Preferences()
	if err != nil {
		t.Fatal(err)
	}
	prefs.MaxRows = 42
	if err := a.SavePreferences(prefs); err != nil {
		t.Fatal(err)
	}
	prefs, err = a.Preferences()
	if err != nil || prefs.MaxRows != 42 {
		t.Fatalf("偏好未持久化: %+v / %v", prefs, err)
	}
}

func TestSavedFolderUseCases(t *testing.T) {
	a, _ := newM5App(t)

	if _, err := a.SaveSavedFolder("  "); !domain.IsCode(err, domain.CodeValidation) {
		t.Fatalf("空目录名应被拒绝: %v", err)
	}
	folders, err := a.SaveSavedFolder(" 报表 ")
	if err != nil || len(folders) != 1 || folders[0] != "报表" {
		t.Fatalf("新建目录失败: %v / %v", folders, err)
	}
	folders, err = a.SaveSavedFolder("报表")
	if err != nil || len(folders) != 1 || folders[0] != "报表" {
		t.Fatalf("重复新建目录应幂等: %v / %v", folders, err)
	}

	q, err := a.SaveSavedQuery(config.SavedQuery{Name: "daily", Folder: "报表", Text: "SELECT 1"})
	if err != nil || q.Folder != "报表" {
		t.Fatalf("保存收藏失败: %+v / %v", q, err)
	}
	folders, err = a.ListSavedFolders()
	if err != nil || len(folders) != 1 || folders[0] != "报表" {
		t.Fatalf("收藏目录列表错误: %v / %v", folders, err)
	}

	if _, err := a.RenameSavedFolder("报表", "运维"); err != nil {
		t.Fatal(err)
	}
	list, err := a.ListSavedQueries()
	if err != nil || len(list) != 1 || list[0].Folder != "运维" || list[0].Name != "daily" {
		t.Fatalf("重命名目录未迁移收藏: %+v / %v", list, err)
	}
	if _, err := a.SaveSavedFolder("报表"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.RenameSavedFolder("运维", "报表"); !domain.IsCode(err, domain.CodeValidation) {
		t.Fatalf("重命名到已存在目录应被拒绝: %v", err)
	}

	if _, err := a.DeleteSavedFolder("不存在"); !domain.IsCode(err, domain.CodeNotFound) {
		t.Fatalf("删除不存在的目录应报 NotFound: %v", err)
	}
	folders, err = a.DeleteSavedFolder("运维")
	if err != nil || len(folders) != 1 || folders[0] != "报表" {
		t.Fatalf("删除目录失败: %v / %v", folders, err)
	}
	list, err = a.ListSavedQueries()
	if err != nil || len(list) != 1 || list[0].Folder != "" || list[0].Name != "daily" {
		t.Fatalf("删除目录应保留收藏并移回根目录: %+v / %v", list, err)
	}
}

func TestDeleteFolderRenamesConflictingFavorite(t *testing.T) {
	a, _ := newM5App(t)
	if _, err := a.SaveSavedQuery(config.SavedQuery{Name: "test", Text: "SELECT root"}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SaveSavedQuery(config.SavedQuery{Name: "test", Folder: "test", Text: "SELECT folder"}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SaveSavedQuery(config.SavedQuery{Name: "test（原目录 test）", Text: "SELECT occupied"}); err != nil {
		t.Fatal(err)
	}

	if _, err := a.DeleteSavedFolder("test"); err != nil {
		t.Fatalf("删除目录不应因同名收藏失败: %v", err)
	}
	list, err := a.ListSavedQueries()
	if err != nil || len(list) != 3 {
		t.Fatalf("收藏数量错误: %+v / %v", list, err)
	}
	names := make(map[string]bool, len(list))
	for _, q := range list {
		if q.Folder != "" {
			t.Fatalf("目录删除后仍有收藏留在目录中: %+v", q)
		}
		names[q.Name] = true
	}
	for _, want := range []string{"test", "test（原目录 test）", "test（原目录 test 2）"} {
		if !names[want] {
			t.Fatalf("缺少重命名后的收藏 %q: %+v", want, list)
		}
	}
}

type exportMetadata struct{ domain.MetadataBrowser }

func (exportMetadata) ListObjects(context.Context, string, string) ([]domain.ObjectInfo, error) {
	return []domain.ObjectInfo{
		{Name: "users", Type: domain.ObjectTable},
		{Name: "orders", Type: domain.ObjectTable},
	}, nil
}

type exportSchema struct{ domain.SchemaEditor }

func (exportSchema) DropObjectScript(_ context.Context, ref domain.ObjectRef) (domain.Script, error) {
	return domain.Script{Statements: []string{`DROP TABLE IF EXISTS "` + ref.Name + `"`}}, nil
}

func (exportSchema) ShowCreate(_ context.Context, ref domain.ObjectRef) (string, error) {
	return `CREATE TABLE "` + ref.Name + `" (id INT)`, nil
}

func TestExportDatabaseStructureIncludesDrop(t *testing.T) {
	a, conn := newM5App(t)
	a.sessions[conn.ID] = &testSession{meta: exportMetadata{}, schema: exportSchema{}}

	sql, err := a.ExportDatabase(context.Background(), conn.Name, "db", true, false, 10)
	if err != nil {
		t.Fatal(err)
	}
	usersDrop := strings.Index(sql, `DROP TABLE IF EXISTS "users";`)
	usersCreate := strings.Index(sql, `CREATE TABLE "users"`)
	ordersDrop := strings.Index(sql, `DROP TABLE IF EXISTS "orders";`)
	ordersCreate := strings.Index(sql, `CREATE TABLE "orders"`)
	if usersDrop < 0 || usersCreate < 0 || usersDrop > usersCreate {
		t.Fatalf("users 应先 DROP 再 CREATE: %s", sql)
	}
	if ordersDrop < 0 || ordersCreate < 0 || ordersDrop > ordersCreate {
		t.Fatalf("orders 应先 DROP 再 CREATE: %s", sql)
	}
	// DROP 不应集中在所有 CREATE 之前，而应紧跟各自表的 CREATE。
	if usersCreate > ordersDrop {
		t.Fatalf("DROP 语句不应集中输出: %s", sql)
	}

	if _, err := a.ExportDatabase(context.Background(), conn.Name, "db", false, false, 10); err == nil || !domain.IsCode(err, domain.CodeValidation) {
		t.Fatalf("未选择导出内容应被拒绝: %v", err)
	}
}

func TestSaveExportFile(t *testing.T) {
	a, _ := newM5App(t)
	path := filepath.Join(t.TempDir(), "nested", "export.sql")
	if err := a.SaveExportFile(path, "SELECT 1;\n"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != "SELECT 1;\n" {
		t.Fatalf("导出文件写入失败: %q / %v", b, err)
	}
}

func TestBITHelpers(t *testing.T) {
	if got := domain.FormatBIT([]byte{0x01, 0x00}); got != "256" {
		t.Fatalf("FormatBIT = %q, want 256", got)
	}
	for input, want := range map[string]uint64{"5": 5, "0xff": 255, "0b101": 5} {
		got, err := domain.ParseBIT(input)
		if err != nil || got != want {
			t.Fatalf("ParseBIT(%q) = %d, %v; want %d", input, got, err, want)
		}
	}
	if _, err := domain.ParseBIT("0b102"); !domain.IsCode(err, domain.CodeValidation) {
		t.Fatalf("非法 BIT 文本应被拒绝: %v", err)
	}
}

func TestNormalizeMySQLBITValues(t *testing.T) {
	a, conn := newM5App(t)
	a.sessions[conn.ID] = &testSession{meta: &testMetadata{schema: domain.TableSchema{
		Columns: []domain.ColumnInfo{{Name: "flags", DataType: "BIT"}},
	}}}
	bin, hexText := "0b101", "0xff"
	rows := []map[string]*string{{"flags": &bin}, {"flags": &hexText}, {"flags": nil}}
	if err := a.normalizeMySQLBITValues(context.Background(), conn.Name, domain.ObjectRef{Name: "t"}, rows); err != nil {
		t.Fatal(err)
	}
	if got := *rows[0]["flags"]; got != "5" {
		t.Fatalf("二进制 BIT 文本未归一: %q", got)
	}
	if got := *rows[1]["flags"]; got != "255" {
		t.Fatalf("十六进制 BIT 文本未归一: %q", got)
	}
	if rows[2]["flags"] != nil {
		t.Fatal("NULL 应保持为 NULL")
	}
}

// docResultSet 给既有 fakeResultSet 补上文档型结果集的 Document 行为。
type docResultSet struct {
	*fakeResultSet
	docs []string
}

func (r *docResultSet) Document() string {
	index := r.fakeResultSet.row - 1
	if index >= 0 && index < len(r.docs) {
		return r.docs[index]
	}
	return ""
}

func TestConsumeResultCollectsJSONDocuments(t *testing.T) {
	rs := &docResultSet{
		fakeResultSet: &fakeResultSet{pages: []domain.ResultPage{makePage(2, 3)}},
		docs:          []string{`{"a":1}`, `{"a":2}`, `{"a":3}`},
	}
	out, err := consumeResult(&CollectSink{}, rs, nil, domain.Query{MaxRows: 0}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Pages) != 1 || len(out.Pages[0].JSONDocuments) != 3 {
		t.Fatalf("原始 JSON 文档未透出: %+v", out.Pages)
	}
	if out.Pages[0].JSONDocuments[2] != `{"a":3}` {
		t.Error("文档顺序不正确")
	}
}
