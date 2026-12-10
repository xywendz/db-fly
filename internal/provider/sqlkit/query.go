package sqlkit

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/xywendz/db-fly/internal/domain"
)

// QueryRunner 是基于 database/sql 的通用查询执行器，方言差异由 SelectDialect 与 DBFor 注入。
type QueryRunner struct {
	DB      *sql.DB
	DBFor   func(ctx context.Context, database string) (*sql.DB, error)
	Dialect SelectDialect
	Op      string
	MapErr  func(error) error
	// ExplainPrefix 把语句包装为执行计划查询（如 "EXPLAIN " / "EXPLAIN QUERY PLAN "）。
	ExplainPrefix string
}

func (r QueryRunner) mapErr(err error) error {
	if r.MapErr != nil {
		return r.MapErr(err)
	}
	return MapError(r.Op, err)
}

func (r QueryRunner) dbFor(ctx context.Context, database string) (*sql.DB, error) {
	if r.DBFor != nil {
		db, err := r.DBFor(ctx, database)
		if err != nil {
			return nil, err
		}
		return db, nil
	}
	return r.DB, nil
}

// Execute 执行查询（或表数据浏览预览）并返回流式结果集。
func (r QueryRunner) Execute(ctx context.Context, q domain.Query) (domain.ResultSet, error) {
	statement, err := BuildPreview(r.Dialect, q)
	if err != nil {
		return nil, err
	}
	db, err := r.dbFor(ctx, q.Database)
	if err != nil {
		return nil, err
	}
	if db == nil {
		return nil, domain.NewError(domain.CodeConnection, r.Op, "没有可用的数据库连接")
	}
	rows, err := db.QueryContext(ctx, statement)
	if err != nil {
		return nil, r.mapErr(err)
	}
	rs, err := NewRowsResultSet(rows, nil, r.Op)
	if err != nil {
		_ = rows.Close()
		return nil, err
	}
	return rs, nil
}

// Count 实现 domain.RowCounter：统计当前过滤条件下的总行数，忽略排序与分页。
func (r QueryRunner) Count(ctx context.Context, q domain.Query) (int64, error) {
	statement, err := BuildCount(r.Dialect, q)
	if err != nil {
		return 0, err
	}
	db, err := r.dbFor(ctx, q.Database)
	if err != nil {
		return 0, err
	}
	if db == nil {
		return 0, domain.NewError(domain.CodeConnection, r.Op, "没有可用的数据库连接")
	}
	var total int64
	if err := db.QueryRowContext(ctx, statement).Scan(&total); err != nil {
		return 0, r.mapErr(err)
	}
	return total, nil
}

// RenderStatement 实现 domain.StatementRenderer：返回本次查询实际执行的方言语句文本，
// 供历史与审计记录使用（浏览表数据时由 Ref / filter / sort / 分页生成 SELECT）。
func (r QueryRunner) RenderStatement(q domain.Query) (string, error) {
	return BuildPreview(r.Dialect, q)
}

// Exec 执行无结果集语句。
func (r QueryRunner) Exec(ctx context.Context, statement, database string) (domain.ExecResult, error) {
	stmt := strings.TrimSpace(statement)
	if stmt == "" {
		return domain.ExecResult{}, domain.NewError(domain.CodeValidation, r.Op, "语句不能为空")
	}
	db, err := r.dbFor(ctx, database)
	if err != nil {
		return domain.ExecResult{}, err
	}
	if db == nil {
		return domain.ExecResult{}, domain.NewError(domain.CodeConnection, r.Op, "没有可用的数据库连接")
	}
	res, err := db.ExecContext(ctx, stmt)
	if err != nil {
		return domain.ExecResult{}, r.mapErr(err)
	}
	affected, _ := res.RowsAffected()
	return domain.ExecResult{
		Statement:    stmt,
		RowsAffected: affected,
		Message:      fmt.Sprintf("执行成功，影响 %d 行", affected),
	}, nil
}

// ExecInTransaction 实现 domain.TxStatementRunner：在同一事务内顺序执行多条语句，
// 供 SQL 脚本导入实现「整篇脚本一个事务」。
func (r QueryRunner) ExecInTransaction(ctx context.Context, statements []string, database string,
	onBefore func(index int, statement string)) (domain.TxExecResult, error) {
	db, err := r.dbFor(ctx, database)
	if err != nil {
		return domain.TxExecResult{}, err
	}
	if db == nil {
		return domain.TxExecResult{}, domain.NewError(domain.CodeConnection, r.Op, "没有可用的数据库连接")
	}
	acquire := func(ctx context.Context) (*sql.Conn, error) {
		conn, err := db.Conn(ctx)
		if err != nil {
			return nil, r.mapErr(err)
		}
		return conn, nil
	}
	return ExecInTransaction(ctx, acquire, statements, onBefore, r.mapErr)
}

// Explain 返回执行计划结果集。
func (r QueryRunner) Explain(ctx context.Context, q domain.Query) (domain.ResultSet, error) {
	if strings.TrimSpace(q.Text) == "" {
		return nil, domain.NewError(domain.CodeValidation, r.Op, "执行计划需要指定 SQL 语句")
	}
	prefix := r.ExplainPrefix
	if prefix == "" {
		prefix = "EXPLAIN "
	}
	upper := strings.ToUpper(strings.TrimSpace(q.Text))
	if !strings.HasPrefix(upper, strings.ToUpper(strings.TrimSpace(prefix))) {
		q.Text = prefix + strings.TrimSpace(q.Text)
	}
	return r.Execute(ctx, q)
}
