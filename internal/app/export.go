package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/xywendz/db-fly/internal/domain"
	"github.com/xywendz/db-fly/internal/platform/export"
)

// ExportDatabase 生成整个数据库的 SQL 导出脚本（建表语句 + 数据 INSERT），
// 不记录查询历史。structure 控制是否包含建表语句，data 控制是否包含数据，
// maxRows 限制单个表导出的行数，防止大表撑爆内存。
func (a *App) ExportDatabase(ctx context.Context, conn, database string, structure, data bool, maxRows int) (string, error) {
	if !structure && !data {
		return "", domain.NewError(domain.CodeValidation, "export", "请至少选择导出结构或数据之一")
	}
	c, err := a.cfgOf(conn)
	if err != nil {
		return "", err
	}
	if !relationalKinds[string(c.Kind)] {
		return "", domain.NewError(domain.CodeUnsupported, "export", "%s 暂不支持整库导出（仅关系型数据库适用）", string(c.Kind))
	}
	if maxRows <= 0 {
		maxRows = 5000
	}
	if maxRows > 500000 {
		maxRows = 500000
	}
	s, err := a.Session(ctx, conn)
	if err != nil {
		return "", err
	}
	objs, err := s.Metadata().ListObjects(ctx, database, "")
	if err != nil {
		return "", err
	}
	tables := make([]string, 0)
	for _, o := range objs {
		if o.Type == domain.ObjectTable {
			tables = append(tables, o.Name)
		}
	}
	if len(tables) == 0 {
		return "", domain.NewError(domain.CodeNotFound, "export", "该数据库下没有可导出的表")
	}

	var b strings.Builder
	quote := func(name string) string { return quoteIdentByKind(string(c.Kind), name) }

	for _, t := range tables {
		ref := domain.ObjectRef{Database: database, Name: t}
		b.WriteString(fmt.Sprintf("-- ===== 表 %s =====\n", t))
		if structure {
			// 每张表各自先 DROP 再 CREATE，使同一张表的结构语句紧邻，便于按表回放。
			// 只在 structure=true 时生成，避免「仅导出数据」时误删目标库已有表。
			script, derr := s.Schema().DropObjectScript(ctx, ref)
			if derr != nil {
				return "", domain.WrapError(domain.CodeQuery, "export", derr, "生成表 %s 删除语句失败", t)
			}
			for _, stmt := range script.Statements {
				stmt = strings.TrimSpace(stmt)
				if stmt == "" {
					continue
				}
				if !strings.HasSuffix(stmt, ";") {
					stmt += ";"
				}
				b.WriteString(stmt + "\n")
			}
			ddl, derr := s.Schema().ShowCreate(ctx, ref)
			if derr != nil {
				return "", domain.WrapError(domain.CodeQuery, "export", derr, "读取表 %s 结构失败", t)
			}
			b.WriteString(ddl)
			if !strings.HasSuffix(strings.TrimSpace(ddl), ";") {
				b.WriteString(";")
			}
			b.WriteString("\n\n")
		}
		if data {
			if !structure {
				b.WriteString(fmt.Sprintf("-- ===== 表 %s 数据 =====\n", t))
			}
			q := domain.Query{
				Language: domain.LangSQL,
				Ref:      ref,
				MaxRows:  maxRows,
				ReadOnly: true,
			}
			execCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
			rs, rsErr := s.Query().Execute(execCtx, q)
			if rsErr != nil {
				cancel()
				return "", domain.WrapError(domain.CodeQuery, "export", rsErr, "读取表 %s 数据失败", t)
			}
			page, perr := collectExportPage(rs, maxRows)
			cancel()
			if perr != nil {
				return "", perr
			}
			if err := export.SQL(&b, t, page, quote); err != nil {
				return "", err
			}
			b.WriteString("\n")
		}
	}
	return b.String(), nil
}

// SaveExportFile 把已生成的导出内容写入用户选择的本地文件。
// 仅用于 GUI 本地模式；Web 模式的 RPC 白名单不包含此方法，避免写服务端任意路径。
func (a *App) SaveExportFile(path, content string) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return domain.NewError(domain.CodeValidation, "export", "请选择导出目录")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return domain.WrapError(domain.CodeIO, "export", err, "创建导出目录失败")
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return domain.WrapError(domain.CodeIO, "export", err, "写入导出文件失败")
	}
	return nil
}

// collectExportPage 把流式结果集收集成单页，施加 maxRows 限制，不记录历史/审计。
func collectExportPage(rs domain.ResultSet, maxRows int) (domain.ResultPage, error) {
	defer rs.Close()
	page := domain.ResultPage{Columns: rs.Columns(), Rows: []domain.Row{}}
	if page.Columns == nil {
		page.Columns = []domain.Column{}
	}
	for rs.Next() {
		if maxRows > 0 && len(page.Rows) >= maxRows {
			page.Truncated = true
			break
		}
		page.Rows = append(page.Rows, rs.Row())
	}
	return page, rs.Err()
}
