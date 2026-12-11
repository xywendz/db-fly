package sqlkit

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/xywendz/db-fly/internal/domain"
)

func TestParseFilterSort(t *testing.T) {
	fs, err := ParseFilterSort("WHERE age > 18 AND status = 'A'", "ORDER BY created_at DESC, id ASC", ANSIQuoter)
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if fs.Where != "age > 18 AND status = 'A'" {
		t.Fatalf("WHERE 片段不正确: %q", fs.Where)
	}
	want := `"created_at" DESC, "id" ASC`
	if fs.OrderBy != want {
		t.Fatalf("ORDER BY 片段不正确: %q，期望 %q", fs.OrderBy, want)
	}

	fs, err = ParseFilterSort("", "schema.name", MySQLQuoter)
	if err != nil {
		t.Fatalf("解析限定列失败: %v", err)
	}
	if fs.OrderBy != "`schema`.`name`" {
		t.Fatalf("限定列引用错误: %q", fs.OrderBy)
	}
}

func TestParseFilterSortRejectsInjection(t *testing.T) {
	cases := []struct {
		name, filter, sort string
	}{
		{"语句分隔符", "id = 1; DROP TABLE users", ""},
		{"行注释", "id = 1 -- x", ""},
		{"块注释", "id = 1 /* x */", ""},
		{"非法方向", "", "id SIDEWAYS"},
		{"非法列名", "", "id); DROP TABLE t"},
		{"空排序项", "", "id ASC, , name"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseFilterSort(tc.filter, tc.sort, ANSIQuoter); err == nil {
				t.Fatalf("应当拒绝 %s", tc.name)
			}
		})
	}
}

func TestBuildPreviewDialects(t *testing.T) {
	ref := domain.ObjectRef{Database: "app", Name: "users"}
	base := domain.Query{Ref: ref, Filter: "age > 18", Sort: "id DESC, name ASC", MaxRows: 25}

	mysql, err := BuildPreview(SelectDialect{
		Quoter: MySQLQuoter,
		Qualified: func(r domain.ObjectRef) (string, error) {
			return MySQLQuoter.Qualified(r.Database, r.Name)
		},
		LimitSuffix: func(n, offset int) string { return " LIMIT " + strconv.Itoa(n) },
	}, base)
	if err != nil {
		t.Fatal(err)
	}
	if mysql != "SELECT * FROM `app`.`users` WHERE age > 18 ORDER BY `id` DESC, `name` ASC LIMIT 25" {
		t.Fatalf("MySQL 预览语句错误: %s", mysql)
	}

	mssql, err := BuildPreview(SelectDialect{
		Quoter: TSQLQuoter,
		Qualified: func(r domain.ObjectRef) (string, error) {
			return TSQLQuoter.Qualified("dbo", r.Name)
		},
		TopPrefix: func(n, offset int) string { return "TOP " + strconv.Itoa(n) + " " },
	}, base)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(mssql, "SELECT TOP 25 * FROM [dbo].[users] WHERE age > 18") {
		t.Fatalf("SQL Server 预览语句错误: %s", mssql)
	}

	oracle, err := BuildPreview(SelectDialect{
		Quoter: ANSIQuoter,
		Qualified: func(r domain.ObjectRef) (string, error) {
			return ANSIQuoter.Qualified(r.Database, r.Name)
		},
		LimitSuffix: func(n, offset int) string { return " FETCH FIRST " + strconv.Itoa(n) + " ROWS ONLY" },
	}, base)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(oracle, "FETCH FIRST 25 ROWS ONLY") {
		t.Fatalf("Oracle 预览语句错误: %s", oracle)
	}
}

func TestBuildPreviewTextPaging(t *testing.T) {
	q := domain.Query{
		Text:      "SELECT id, name FROM users WHERE age > 18 ORDER BY id;",
		TextPaged: true,
		MaxRows:   50,
		Offset:    100,
	}
	pageText := func(text string, limit, offset int) string {
		return "SELECT * FROM (" + text + ") AS p LIMIT " + strconv.Itoa(limit) + " OFFSET " + strconv.Itoa(offset)
	}

	got, err := BuildPreview(SelectDialect{PageText: pageText}, q)
	if err != nil {
		t.Fatal(err)
	}
	want := "SELECT * FROM (SELECT id, name FROM users WHERE age > 18 ORDER BY id) AS p LIMIT 50 OFFSET 100"
	if got != want {
		t.Fatalf("自定义 SQL 分页语句错误:\n got: %s\nwant: %s", got, want)
	}

	// 首页偏移为 0 时不包装语句，保持原始 SQL。
	first := q
	first.Offset = 0
	got, err = BuildPreview(SelectDialect{PageText: pageText}, first)
	if err != nil {
		t.Fatal(err)
	}
	if got != strings.TrimSpace(q.Text) {
		t.Fatalf("首页不应包装语句: %s", got)
	}

	// 未配置方言分页器时明确报错，而不是静默返回全量结果。
	if _, err := BuildPreview(SelectDialect{}, q); err == nil {
		t.Fatal("方言不支持文本分页时应返回错误")
	}
	// 未开启 TextPaged 时仍禁止把分页偏移用于自定义 SQL。
	plain := q
	plain.TextPaged = false
	if _, err := BuildPreview(SelectDialect{PageText: pageText}, plain); err == nil {
		t.Fatal("未开启文本分页时应拒绝 offset")
	}
}

func TestBuildConditionsAndOrderTerms(t *testing.T) {
	where, err := BuildConditions([]domain.FilterCondition{
		{Column: "name", Operator: "LIKE", Value: "A'%"},
		{Column: "age", Operator: ">", Value: "18", Join: "AND"},
		{Column: "status", Operator: "IN", Value: "A, B", Join: "OR"},
		{Column: "deleted_at", Operator: "IS NULL", Join: "AND"},
	}, MySQLQuoter)
	if err != nil {
		t.Fatal(err)
	}
	want := "`name` LIKE 'A''%' AND `age` > '18' OR `status` IN ('A', 'B') AND `deleted_at` IS NULL"
	if where != want {
		t.Fatalf("结构化过滤条件错误:\n got: %s\nwant: %s", where, want)
	}
	order, err := BuildOrderTerms([]domain.SortTerm{
		{Column: "id", Desc: true}, {Column: "name"},
	}, MySQLQuoter)
	if err != nil {
		t.Fatal(err)
	}
	if order != "`id` DESC, `name` ASC" {
		t.Fatalf("结构化排序错误: %s", order)
	}
	if _, err := BuildConditions([]domain.FilterCondition{
		{Column: "id", Operator: "SLEEP(1)", Value: "1"},
	}, MySQLQuoter); err == nil {
		t.Fatal("非法操作符应被拒绝")
	}
}

func TestBuildPreviewPaging(t *testing.T) {
	ref := domain.ObjectRef{Database: "app", Name: "users"}
	q := domain.Query{
		Ref: ref, MaxRows: 50, Offset: 100,
		Conditions: []domain.FilterCondition{{Column: "age", Operator: ">", Value: "18"}},
		OrderTerms: []domain.SortTerm{{Column: "id", Desc: true}},
	}
	mysql, err := BuildPreview(SelectDialect{
		Quoter: MySQLQuoter,
		Qualified: func(r domain.ObjectRef) (string, error) {
			return MySQLQuoter.Qualified(r.Database, r.Name)
		},
		LimitSuffix: func(n, offset int) string {
			return " LIMIT " + strconv.Itoa(n) + " OFFSET " + strconv.Itoa(offset)
		},
	}, q)
	if err != nil {
		t.Fatal(err)
	}
	want := "SELECT * FROM `app`.`users` WHERE `age` > '18' ORDER BY `id` DESC LIMIT 50 OFFSET 100"
	if mysql != want {
		t.Fatalf("分页语句错误:\n got: %s\nwant: %s", mysql, want)
	}

	tsql, err := BuildPreview(SelectDialect{
		Quoter:      TSQLQuoter,
		Qualified:   func(r domain.ObjectRef) (string, error) { return TSQLQuoter.Qualified(r.Name) },
		TopPrefix:   func(n, offset int) string { return "" },
		PageOrderBy: "(SELECT NULL)",
		LimitSuffix: func(n, offset int) string {
			return " OFFSET " + strconv.Itoa(offset) + " ROWS FETCH NEXT " + strconv.Itoa(n) + " ROWS ONLY"
		},
	}, domain.Query{Ref: ref, MaxRows: 20, Offset: 40})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(tsql, "ORDER BY (SELECT NULL) OFFSET 40 ROWS FETCH NEXT 20 ROWS ONLY") {
		t.Fatalf("T-SQL 分页语句错误: %s", tsql)
	}
}

func TestBuildPreviewRejectsFilterWithCustomSQL(t *testing.T) {
	_, err := BuildPreview(SelectDialect{
		Quoter:    ANSIQuoter,
		Qualified: func(r domain.ObjectRef) (string, error) { return ANSIQuoter.Ident(r.Name) },
	}, domain.Query{Text: "SELECT 1", Filter: "id > 1"})
	if err == nil {
		t.Fatal("自定义 SQL 与 filter 同时出现时应报错")
	}
}

func TestBuildCount(t *testing.T) {
	dialect := SelectDialect{
		Quoter: MySQLQuoter,
		Qualified: func(r domain.ObjectRef) (string, error) {
			return MySQLQuoter.Qualified(r.Database, r.Name)
		},
		LimitSuffix: func(n, offset int) string { return " LIMIT " + strconv.Itoa(n) },
	}
	ref := domain.ObjectRef{Database: "app", Name: "users"}

	cases := []struct {
		name string
		q    domain.Query
		want string
	}{
		{
			name: "filter without conditions",
			q: domain.Query{
				Ref: ref, Text: "SELECT 1 FROM ignored", Filter: "age > 18",
				Sort: "id DESC", OrderTerms: []domain.SortTerm{{Column: "name"}},
				MaxRows: 25, Offset: 100,
			},
			want: "SELECT COUNT(*) FROM `app`.`users` WHERE age > 18",
		},
		{
			name: "structured conditions",
			q: domain.Query{
				Ref: ref, Filter: "ignored = 1",
				Conditions: []domain.FilterCondition{
					{Column: "status", Operator: "=", Value: "A"},
					{Column: "age", Operator: ">", Value: "18", Join: "AND"},
				},
				Sort: "id DESC", MaxRows: 10, Offset: 5,
			},
			want: "SELECT COUNT(*) FROM `app`.`users` WHERE `status` = 'A' AND `age` > '18'",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := BuildCount(dialect, tc.q)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("计数语句错误:\n got: %s\nwant: %s", got, tc.want)
			}
			upper := strings.ToUpper(got)
			for _, kw := range []string{"LIMIT", "OFFSET", "ORDER BY", "IGNORED"} {
				if strings.Contains(upper, kw) {
					t.Fatalf("计数语句不应包含 %s: %s", kw, got)
				}
			}
		})
	}
}

func TestColumnDefinition(t *testing.T) {
	def, err := ColumnDefinition(ColumnConfig{
		Quoter: ANSIQuoter, Op: "test",
		AutoIncrementSuffix: "GENERATED BY DEFAULT AS IDENTITY",
	}, domain.ColumnSpec{Name: "id", Type: "bigint", PrimaryKey: true, AutoIncrement: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(def, `"id" bigint NOT NULL GENERATED BY DEFAULT AS IDENTITY`) {
		t.Fatalf("字段定义错误: %s", def)
	}
	value := "O'Brien"
	def, err = ColumnDefinition(ColumnConfig{Quoter: ANSIQuoter, Op: "test"},
		domain.ColumnSpec{Name: "name", Type: "text", Nullable: true, Default: &value})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(def, "DEFAULT 'O''Brien'") {
		t.Fatalf("默认值转义错误: %s", def)
	}
}

func TestTableOps(t *testing.T) {
	ops := TableOps{
		Name:      "test",
		Qualified: func(r domain.ObjectRef) (string, error) { return ANSIQuoter.Qualified(r.Database, r.Name) },
		Statements: func(a domain.TableAction, _ domain.ObjectRef, q string) ([]string, error) {
			if a == domain.TableActionTruncate {
				return []string{"TRUNCATE TABLE " + q}, nil
			}
			return []string{"DELETE FROM " + q}, nil
		},
		Database: func(r domain.ObjectRef) string { return r.Database },
	}
	truncate, err := ops.TableActionScript(nil, domain.ObjectRef{Database: "app", Name: "users"}, domain.TableActionTruncate)
	if err != nil {
		t.Fatal(err)
	}
	if truncate.Statements[0] != `TRUNCATE TABLE "app"."users"` || truncate.Database != "app" || len(truncate.Warnings) == 0 {
		t.Fatalf("TRUNCATE 脚本错误: %+v", truncate)
	}
	empty, err := ops.TableActionScript(nil, domain.ObjectRef{Database: "app", Name: "users"}, domain.TableActionEmpty)
	if err != nil {
		t.Fatal(err)
	}
	if empty.Statements[0] != `DELETE FROM "app"."users"` {
		t.Fatalf("EMPTY 脚本错误: %+v", empty)
	}
	if _, err := ops.TableActionScript(nil, domain.ObjectRef{Name: "t"}, "bogus"); err == nil {
		t.Fatal("非法动作应被拒绝")
	}
}

func TestRenderCreateTable(t *testing.T) {
	schema := domain.TableSchema{
		Ref: domain.ObjectRef{Name: "users"},
		Columns: []domain.ColumnInfo{
			{Name: "id", RawType: "bigint", AutoIncrement: true},
			{Name: "name", RawType: "varchar(64)", Nullable: true, PrimaryKey: false},
		},
		Indexes: []domain.IndexInfo{{Name: "idx_name", Columns: []string{"name"}, Unique: true}},
	}
	text := RenderCreateTable(ANSIQuoter, schema, `"public"."users"`, "测试")
	if !strings.Contains(text, "CREATE TABLE \"public\".\"users\"") ||
		!strings.Contains(text, `CREATE UNIQUE INDEX "idx_name" ON "public"."users" ("name")`) ||
		!strings.HasPrefix(text, "-- 测试") {
		t.Fatalf("渲染结果错误:\n%s", text)
	}
}

var scriptTestStatements []string

type scriptTestDriver struct{}

func (scriptTestDriver) Open(string) (driver.Conn, error) { return scriptTestConn{}, nil }

type scriptTestConn struct{}

func (scriptTestConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("not implemented")
}
func (scriptTestConn) Close() error              { return nil }
func (scriptTestConn) Begin() (driver.Tx, error) { return nil, errors.New("not implemented") }
func (scriptTestConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	scriptTestStatements = append(scriptTestStatements, query)
	return driver.RowsAffected(0), nil
}

func init() {
	sql.Register("dbfly-sqlkit-recording", scriptTestDriver{})
}

func TestScriptRunnerApplyUsesDefaultPoolWhenDatabaseEmpty(t *testing.T) {
	scriptTestStatements = nil
	db, err := sql.Open("dbfly-sqlkit-recording", "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var gotDatabases []string
	runner := ScriptRunner{
		DBFor: func(_ context.Context, database string) (*sql.DB, error) {
			gotDatabases = append(gotDatabases, database)
			return db, nil
		},
	}
	result, err := runner.Apply(context.Background(), domain.Script{
		Statements: []string{"CREATE DATABASE demo"},
	})
	if err != nil {
		t.Fatalf("执行脚本失败: %v", err)
	}
	if len(gotDatabases) != 1 || gotDatabases[0] != "" {
		t.Fatalf("DBFor 调用参数错误: %#v", gotDatabases)
	}
	if len(result.Outcomes) != 1 || len(scriptTestStatements) != 1 || scriptTestStatements[0] != "CREATE DATABASE demo" {
		t.Fatalf("脚本未正确执行: outcomes=%#v statements=%#v", result.Outcomes, scriptTestStatements)
	}
}
