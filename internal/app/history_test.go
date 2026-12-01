package app

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/xywendz/db-fly/internal/domain"
	"github.com/xywendz/db-fly/internal/platform/config"
)

type testSchemaEditor struct {
	domain.SchemaEditor
	applied []domain.Script
	err     error
}

func (e *testSchemaEditor) Apply(_ context.Context, script domain.Script) (domain.ApplyResult, error) {
	e.applied = append(e.applied, script)
	if e.err != nil {
		return domain.ApplyResult{}, e.err
	}
	outcomes := make([]domain.ExecOutcome, 0, len(script.Statements))
	for _, stmt := range script.Statements {
		outcomes = append(outcomes, domain.ExecOutcome{Statement: stmt, RowsAffected: 1})
	}
	return domain.ApplyResult{Outcomes: outcomes}, nil
}

type testQueryExecutor struct {
	domain.QueryExecutor
	rendered string
}

func (e *testQueryExecutor) RenderStatement(domain.Query) (string, error) {
	return e.rendered, nil
}

func TestJoinStatements(t *testing.T) {
	if got := joinStatements(nil); got != "" {
		t.Fatalf("空语句列表应返回空串，得到 %q", got)
	}
	got := joinStatements([]string{" SELECT 1; ", "", "UPDATE t SET a = 1"})
	if got != "SELECT 1;\nUPDATE t SET a = 1" {
		t.Fatalf("语句拼接错误: %q", got)
	}

	many := make([]string, maxHistoryStatements+5)
	for i := range many {
		many[i] = "INSERT INTO t VALUES (" + string(rune('a'+i%26)) + ")"
	}
	got = joinStatements(many)
	if !strings.Contains(got, "共 25 条语句，仅保留前 20 条") {
		t.Fatalf("超长语句列表应标注总数: %q", got)
	}
	if strings.Count(got, "INSERT INTO t") != maxHistoryStatements {
		t.Fatalf("应只保留前 %d 条语句: %q", maxHistoryStatements, got)
	}
}

func TestStatementTextUsesRenderer(t *testing.T) {
	rendered := "SELECT * FROM `db`.`t` WHERE `a` = 'x' LIMIT 1000"
	sess := &testSession{query: &testQueryExecutor{rendered: rendered}}

	if got := statementText(sess, domain.Query{Ref: domain.ObjectRef{Database: "db", Name: "t"}}); got != rendered {
		t.Fatalf("浏览表数据应记录模块生成的语句，得到 %q", got)
	}
	if got := statementText(sess, domain.Query{Text: "SELECT 1"}); got != "SELECT 1" {
		t.Fatalf("自定义 SQL 应原样记录，得到 %q", got)
	}
	if got := statementText(&testSession{}, domain.Query{Ref: domain.ObjectRef{Name: "t"}}); got != "" {
		t.Fatalf("未实现渲染端口时应返回空串，得到 %q", got)
	}
}

func TestApplyScriptRecordsSQLHistory(t *testing.T) {
	ctx := context.Background()
	a, conn := newM5App(t)
	editor := &testSchemaEditor{}
	a.sessions[conn.ID] = &testSession{caps: editCaps(), schema: editor}

	script := domain.Script{
		Format:     "sql",
		Database:   "db",
		Statements: []string{"CREATE TABLE `db`.`t` (`id` INT);", "ALTER TABLE `db`.`t` ADD COLUMN `a` INT;"},
	}
	if _, err := a.ApplyScript(ctx, conn.Name, script); err != nil {
		t.Fatalf("执行脚本失败: %v", err)
	}
	history, err := a.ListHistory(0)
	if err != nil || len(history) != 1 {
		t.Fatalf("结构变更应写入历史: %+v / %v", history, err)
	}
	entry := history[0]
	if entry.Action != "apply_script" || entry.Language != string(domain.LangSQL) || !entry.OK {
		t.Fatalf("历史条目字段错误: %+v", entry)
	}
	if !strings.Contains(entry.Text, "CREATE TABLE") || !strings.Contains(entry.Text, "ALTER TABLE") {
		t.Fatalf("历史应保存完整 DDL 文本: %q", entry.Text)
	}
	if entry.Database != "db" || entry.Rows != 2 {
		t.Fatalf("历史应记录库名与影响行数: %+v", entry)
	}

	// 执行失败也要留下可追溯的脚本。
	a.sessions[conn.ID] = &testSession{caps: editCaps(), schema: &testSchemaEditor{err: domain.NewError(domain.CodeQuery, "apply_script", "boom")}}
	if _, err := a.ApplyScript(ctx, conn.Name, script); err == nil {
		t.Fatal("应返回执行错误")
	}
	history, _ = a.ListHistory(1)
	if len(history) != 1 || history[0].OK || !strings.Contains(history[0].Text, "CREATE TABLE") {
		t.Fatalf("失败的结构变更也应记录语句: %+v", history)
	}
}

func TestApplyDataEditRecordsSQLHistory(t *testing.T) {
	ctx := context.Background()
	a, conn := newM5App(t)
	editor := &testDataEditor{}
	a.sessions[conn.ID] = &testSession{caps: editCaps(), data: editor, meta: &testMetadata{}}

	if _, err := a.ApplyDataEdit(ctx, conn.Name, sampleEditRequest()); err != nil {
		t.Fatalf("回写失败: %v", err)
	}
	history, err := a.ListHistory(0)
	if err != nil || len(history) != 1 {
		t.Fatalf("数据回写应写入历史: %+v / %v", history, err)
	}
	if history[0].Action != "data_edit" || !strings.Contains(history[0].Text, "UPDATE") {
		t.Fatalf("历史应保存回写语句: %+v", history[0])
	}
}

func TestHistoryRetentionLimit(t *testing.T) {
	if maxHistoryEntries != 500 {
		t.Fatalf("默认保留条数应为 500，实际 %d", maxHistoryEntries)
	}
	items := make([]config.QueryHistoryEntry, 0, maxHistoryEntries+20)
	for i := 0; i < maxHistoryEntries+20; i++ {
		items = config.AppendHistoryEntries(items,
			config.QueryHistoryEntry{Action: "query", Text: fmt.Sprintf("SELECT %d", i), OK: true},
			maxHistoryEntries)
	}
	if len(items) != maxHistoryEntries {
		t.Fatalf("历史应保留 %d 条，实际 %d 条", maxHistoryEntries, len(items))
	}
	if items[0].Text != fmt.Sprintf("SELECT %d", maxHistoryEntries+19) {
		t.Fatalf("最新记录应排在最前，实际 %q", items[0].Text)
	}

	// 历史文件按上限落盘，不会无限增长。
	a, _ := newM5App(t)
	if err := a.mutateHistory(func([]config.QueryHistoryEntry) ([]config.QueryHistoryEntry, error) {
		return items, nil
	}); err != nil {
		t.Fatal(err)
	}
	loaded, err := a.History.Load()
	if err != nil || len(loaded) != maxHistoryEntries {
		t.Fatalf("历史文件应保留 %d 条: %d / %v", maxHistoryEntries, len(loaded), err)
	}
}

func TestLanguageHelpers(t *testing.T) {
	if got := languageOfScript("mongo_command"); got != domain.LangMongoFilter {
		t.Fatalf("mongo 命令应映射为 mongo_filter，得到 %q", got)
	}
	if got := languageOfScript("redis_command"); got != domain.LangRedis {
		t.Fatalf("redis 命令应映射为 redis，得到 %q", got)
	}
	if got := languageOfScript("es_command"); got != domain.LangESDSL {
		t.Fatalf("es 命令应映射为 es_dsl，得到 %q", got)
	}
	if got := languageOfScript(""); got != domain.LangSQL {
		t.Fatalf("默认应为 sql，得到 %q", got)
	}
	if got := languageOfCaps(domain.CapabilitySet{domain.CapKeyValues: true}); got != domain.LangRedis {
		t.Fatalf("键值型能力应映射为 redis，得到 %q", got)
	}
	if got := languageOfCaps(domain.CapabilitySet{domain.CapESDSL: true}); got != domain.LangESDSL {
		t.Fatalf("ES 能力应映射为 es_dsl，得到 %q", got)
	}
}
