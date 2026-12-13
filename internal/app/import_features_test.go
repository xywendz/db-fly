package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xywendz/db-fly/internal/domain"
)

// autoCreateSchema 记录建表脚本的生成与执行，供自动建表测试使用。
type autoCreateSchema struct {
	domain.SchemaEditor
	generated []domain.Script
	applied   []domain.Script
}

func (s *autoCreateSchema) CreateTableScript(_ context.Context, def domain.TableDefinition) (domain.Script, error) {
	script := domain.Script{
		Format:     "sql",
		Statements: []string{"CREATE TABLE " + def.Ref.Name + " (id INTEGER)"},
	}
	s.generated = append(s.generated, script)
	return script, nil
}

func (s *autoCreateSchema) Apply(_ context.Context, script domain.Script) (domain.ApplyResult, error) {
	s.applied = append(s.applied, script)
	return domain.ApplyResult{}, nil
}

func TestResolveSQLiteHostDefault(t *testing.T) {
	a, conn := newM5App(t)
	c := conn
	c.Kind = domain.KindSQLite
	c.Host = ""
	c.Params = nil

	resolved := a.resolveSQLiteHost(c)
	want := a.DefaultSQLitePath()
	if resolved.Host != want {
		t.Fatalf("空路径应解析为 %q，实际 %q", want, resolved.Host)
	}
	if !filepath.IsAbs(want) || filepath.Base(want) != "default.db" {
		t.Fatalf("默认库应为数据目录下的绝对路径 default.db，实际 %q", want)
	}
	// 显式 :memory: 与文件路径保持不变。
	c.Host = ":memory:"
	if got := a.resolveSQLiteHost(c); got.Host != ":memory:" {
		t.Fatalf(":memory: 不应被改写，实际 %q", got.Host)
	}
	c.Host = "D:/data/app.db"
	if got := a.resolveSQLiteHost(c); got.Host != "D:/data/app.db" {
		t.Fatalf("已有路径不应被改写，实际 %q", got.Host)
	}
	// 非 SQLite 不受影响。
	mysql := conn
	mysql.Host = ""
	if got := a.resolveSQLiteHost(mysql); got.Host != "" {
		t.Fatalf("非 SQLite 不应解析默认路径，实际 %q", got.Host)
	}
}

func TestImportFilePastedSQL(t *testing.T) {
	ctx := context.Background()
	a, conn := newM5App(t)
	exec := &txQueryExecutor{}
	a.sessions[conn.ID] = &testSession{caps: editCaps(), query: exec}
	ref := domain.ObjectRef{Database: "db", Name: "t"}

	out, err := a.ImportFile(ctx, conn.Name, ref, "", ImportOptions{
		Format: "sql", Text: "INSERT INTO t VALUES (1);\nINSERT INTO t VALUES (2);",
	})
	if err != nil || out.Format != "sql" || out.Statements != 2 {
		t.Fatalf("粘贴 SQL 导入失败: %+v / %v", out, err)
	}
	if exec.execCount != 2 {
		t.Fatalf("粘贴 SQL 应逐条执行 2 条，实际 %d", exec.execCount)
	}

	// 粘贴文本不支持 CSV。
	if _, err := a.ImportFile(ctx, conn.Name, ref, "", ImportOptions{
		Format: "csv", Text: "a,b\n1,2",
	}); err == nil {
		t.Fatal("粘贴文本仅支持 SQL / JSON，CSV 应被拒绝")
	}
}

func TestImportFilePastedJSON(t *testing.T) {
	ctx := context.Background()
	a, conn := newM5App(t)
	editor := &testDataEditor{}
	a.sessions[conn.ID] = &testSession{caps: editCaps(), data: editor, meta: &testMetadata{}}
	ref := domain.ObjectRef{Database: "db", Name: "t"}

	out, err := a.ImportFile(ctx, conn.Name, ref, "", ImportOptions{
		Format: "json",
		Text:   `[{"id":1,"name":"alice"},{"id":2,"name":"bob"}]`,
	})
	if err != nil || out.Rows != 2 || out.Result.Applied != 2 {
		t.Fatalf("粘贴 JSON 导入失败: %+v / %v", out, err)
	}
	if len(editor.applied) == 0 || editor.applied[0].Edits[0].Kind != domain.EditInsert {
		t.Fatalf("粘贴 JSON 应生成参数化插入: %+v", editor.applied)
	}
}

func TestInferImportColumns(t *testing.T) {
	rows := []map[string]*string{
		{"id": strPtr("1"), "score": strPtr("1.5"), "name": strPtr("alice"), "empty": nil},
		{"id": strPtr("2"), "score": strPtr("2"), "name": strPtr("bob"), "empty": strPtr("")},
	}
	cols := inferImportColumns([]string{"id", "score", "name", "empty"}, rows)
	want := map[string]string{"id": "INTEGER", "score": "DECIMAL(18, 4)", "name": "VARCHAR(255)", "empty": "VARCHAR(255)"}
	if len(cols) != len(want) {
		t.Fatalf("列数不符: %+v", cols)
	}
	for _, col := range cols {
		if col.Type != want[col.Name] || !col.Nullable {
			t.Fatalf("列 %s 推断错误: type=%s nullable=%v", col.Name, col.Type, col.Nullable)
		}
	}
}

// createTableCaps 在编辑能力基础上追加建表能力，供自动建表测试使用。
func createTableCaps() domain.CapabilitySet {
	caps := editCaps()
	caps[domain.CapCreateTable] = true
	return caps
}

// notFoundMetadata 模拟目标对象不存在，使自动建表逻辑走到建表分支。
type notFoundMetadata struct {
	domain.MetadataBrowser
}

func (notFoundMetadata) Describe(context.Context, domain.ObjectRef) (domain.TableSchema, error) {
	return domain.TableSchema{}, domain.NewError(domain.CodeNotFound, "test.metadata", "对象不存在")
}

func TestImportAutoCreateTableDryRun(t *testing.T) {
	ctx := context.Background()
	a, conn := newM5App(t)
	schema := &autoCreateSchema{}
	a.sessions[conn.ID] = &testSession{caps: createTableCaps(), schema: schema, data: &testDataEditor{}, meta: notFoundMetadata{}}
	ref := domain.ObjectRef{Database: "db", Name: "new_table"}
	dir := t.TempDir()
	csvPath := filepath.Join(dir, "rows.csv")
	if err := os.WriteFile(csvPath, []byte("id,name\n1,alice\n2,bob\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := a.ImportFile(ctx, conn.Name, ref, csvPath, ImportOptions{
		HasHeader: true, DryRun: true, AutoCreateTable: true,
	})
	if err != nil {
		t.Fatalf("自动建表预览失败: %v", err)
	}
	if !strings.Contains(strings.Join(out.Preview, "\n"), "CREATE TABLE") {
		t.Fatalf("预览应包含建表语句: %+v", out.Preview)
	}
	if len(schema.generated) != 1 || len(schema.applied) != 0 {
		t.Fatalf("dry-run 应生成但不执行建表脚本: generated=%d applied=%d", len(schema.generated), len(schema.applied))
	}
}

func TestImportAutoCreateTableApplies(t *testing.T) {
	ctx := context.Background()
	a, conn := newM5App(t)
	schema := &autoCreateSchema{}
	a.sessions[conn.ID] = &testSession{caps: createTableCaps(), schema: schema, data: &testDataEditor{}, meta: notFoundMetadata{}}
	ref := domain.ObjectRef{Database: "db", Name: "new_table"}
	dir := t.TempDir()
	csvPath := filepath.Join(dir, "rows.csv")
	if err := os.WriteFile(csvPath, []byte("id,name\n1,alice\n2,bob\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := a.ImportFile(ctx, conn.Name, ref, csvPath, ImportOptions{
		HasHeader: true, AutoCreateTable: true,
	})
	if err != nil || out.Result.Applied != 2 {
		t.Fatalf("自动建表导入失败: %+v / %v", out, err)
	}
	if len(schema.applied) != 1 {
		t.Fatalf("应执行 1 份建表脚本，实际 %d", len(schema.applied))
	}
}
