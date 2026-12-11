package mssql

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/xywendz/db-fly/internal/domain"
	"github.com/xywendz/db-fly/internal/provider/sqlkit"
)

type queryExecutor struct {
	db  *sql.DB
	cfg domain.ConnectionConfig
}

// acquire 取得独占连接并切换数据库上下文（T-SQL 的 USE 只在当前连接生效）。
func (e *queryExecutor) acquire(ctx context.Context, database string) (*sql.Conn, error) {
	conn, err := e.db.Conn(ctx)
	if err != nil {
		return nil, mapQueryError(err)
	}
	if database != "" && database != e.cfg.Database {
		q, err := quoteIdent(database)
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
		if _, err := conn.ExecContext(ctx, "USE "+q); err != nil {
			_ = conn.Close()
			return nil, mapQueryError(err)
		}
	}
	return conn, nil
}

// RenderStatement 实现 domain.StatementRenderer：生成表数据浏览的 T-SQL（支持 filter / sort），
// 或原样返回自定义 SQL，供历史与审计记录使用。
func (e *queryExecutor) RenderStatement(q domain.Query) (string, error) {
	return sqlkit.BuildPreview(selectDialect(), q)
}

// Count 实现 domain.RowCounter：统计表数据浏览过滤后的总行数。
func (e *queryExecutor) Count(ctx context.Context, q domain.Query) (int64, error) {
	stmt, err := sqlkit.BuildCount(selectDialect(), q)
	if err != nil {
		return 0, err
	}
	conn, err := e.acquire(ctx, q.Database)
	if err != nil {
		return 0, err
	}
	defer conn.Close()

	var total int64
	if err := conn.QueryRowContext(ctx, stmt).Scan(&total); err != nil {
		return 0, mapQueryError(err)
	}
	return total, nil
}

func selectDialect() sqlkit.SelectDialect {
	return sqlkit.SelectDialect{
		Quoter: sqlkit.TSQLQuoter,
		Qualified: func(ref domain.ObjectRef) (string, error) {
			return quoteQualified("", defaultSchema(ref.Schema), ref.Name)
		},
		TopPrefix: func(limit, offset int) string {
			if offset > 0 {
				return ""
			}
			return fmt.Sprintf("TOP %d ", limit)
		},
		// T-SQL 的 OFFSET 必须搭配 ORDER BY，且不能与 TOP 同用。
		PageOrderBy: "(SELECT NULL)",
		LimitSuffix: func(limit, offset int) string {
			if offset > 0 {
				return fmt.Sprintf(" OFFSET %d ROWS FETCH NEXT %d ROWS ONLY", offset, limit)
			}
			return ""
		},
		// T-SQL 的 OFFSET 必须搭配 ORDER BY；派生表同样需要别名。
		PageText: func(text string, limit, offset int) string {
			return fmt.Sprintf("SELECT * FROM (%s) AS dbfly_page ORDER BY (SELECT NULL) OFFSET %d ROWS FETCH NEXT %d ROWS ONLY",
				text, offset, limit)
		},
	}
}

func (e *queryExecutor) Execute(ctx context.Context, q domain.Query) (domain.ResultSet, error) {
	if q.Language != "" && q.Language != domain.LangSQL {
		return nil, domain.NewError(domain.CodeUnsupported, "sqlserver.query",
			"SQL Server 模块只支持 T-SQL，收到 %q", q.Language)
	}
	statement, err := e.RenderStatement(q)
	if err != nil {
		return nil, err
	}
	q.Text = statement
	batches := splitBatches(q.Text)
	if len(batches) == 0 {
		return nil, domain.NewError(domain.CodeValidation, "sqlserver.query", "查询内容不能为空")
	}
	conn, err := e.acquire(ctx, q.Database)
	if err != nil {
		return nil, err
	}

	var (
		sets     []*sql.Rows
		affected int64
		messages []domain.ServerMessage
	)
	fail := func(err error) (domain.ResultSet, error) {
		for _, rows := range sets {
			_ = rows.Close()
		}
		_ = conn.Close()
		return nil, mapQueryError(err)
	}

	for _, batch := range batches {
		if isResultBatch(batch) {
			rows, err := conn.QueryContext(ctx, batch)
			if err != nil {
				return fail(err)
			}
			sets = append(sets, rows)
			continue
		}
		r, err := conn.ExecContext(ctx, batch)
		if err != nil {
			return fail(err)
		}
		n, _ := r.RowsAffected()
		affected += n
		messages = append(messages, domain.ServerMessage{
			Level: "info", Text: fmt.Sprintf("影响 %d 行", n),
		})
	}
	rs, err := newBatchResultSet(sets, conn, affected, messages, nil)
	if err != nil {
		return fail(err)
	}
	return rs, nil
}

func (e *queryExecutor) Exec(ctx context.Context, statement, database string) (domain.ExecResult, error) {
	batches := splitBatches(statement)
	if len(batches) == 0 {
		return domain.ExecResult{}, domain.NewError(domain.CodeValidation, "sqlserver.exec", "语句不能为空")
	}
	conn, err := e.acquire(ctx, database)
	if err != nil {
		return domain.ExecResult{}, err
	}
	defer conn.Close()

	var affected int64
	for _, batch := range batches {
		r, err := conn.ExecContext(ctx, batch)
		if err != nil {
			return domain.ExecResult{}, mapQueryError(err)
		}
		n, _ := r.RowsAffected()
		affected += n
	}
	return domain.ExecResult{
		Statement:    statement,
		RowsAffected: affected,
		Message:      fmt.Sprintf("执行成功，影响 %d 行", affected),
	}, nil
}

// ExecInTransaction 实现 domain.TxStatementRunner：整篇 SQL 脚本在同一事务内执行。
// T-SQL 的 GO 是客户端批分隔符（不是语句），因此单条语句内部仍按批拆分后在同一事务里逐批执行。
func (e *queryExecutor) ExecInTransaction(ctx context.Context, statements []string, database string,
	onBefore func(index int, statement string)) (domain.TxExecResult, error) {
	if len(statements) == 0 {
		return domain.TxExecResult{}, domain.NewError(domain.CodeValidation, "sqlserver.exec", "语句不能为空")
	}
	conn, err := e.acquire(ctx, database)
	if err != nil {
		return domain.TxExecResult{}, err
	}
	defer conn.Close()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return domain.TxExecResult{}, mapQueryError(err)
	}
	// 提交成功后 Rollback 返回 ErrTxDone，可安全忽略。
	defer func() { _ = tx.Rollback() }()

	result := domain.TxExecResult{}
	for i, statement := range statements {
		stmt := strings.TrimSpace(statement)
		if stmt == "" {
			continue
		}
		if onBefore != nil {
			onBefore(i+1, stmt)
		}
		for _, batch := range splitBatches(stmt) {
			r, err := tx.ExecContext(ctx, batch)
			if err != nil {
				return result, mapQueryError(err)
			}
			n, _ := r.RowsAffected()
			result.RowsAffected += n
		}
		result.Statements = append(result.Statements, stmt)
		result.Applied++
	}
	if err := tx.Commit(); err != nil {
		return result, mapQueryError(err)
	}
	return result, nil
}

// Explain 使用 SET SHOWPLAN_ALL 返回文本执行计划，不实际执行查询。
func (e *queryExecutor) Explain(ctx context.Context, q domain.Query) (domain.ResultSet, error) {
	if q.Language != "" && q.Language != domain.LangSQL {
		return nil, domain.NewError(domain.CodeUnsupported, "sqlserver.explain", "执行计划仅支持 T-SQL")
	}
	if strings.TrimSpace(q.Text) == "" {
		return nil, domain.NewError(domain.CodeValidation, "sqlserver.explain", "查询内容不能为空")
	}
	conn, err := e.acquire(ctx, q.Database)
	if err != nil {
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, "SET SHOWPLAN_ALL ON"); err != nil {
		_ = conn.Close()
		return nil, mapQueryError(err)
	}
	rows, err := conn.QueryContext(ctx, q.Text)
	if err != nil {
		_, _ = conn.ExecContext(ctx, "SET SHOWPLAN_ALL OFF")
		_ = conn.Close()
		return nil, mapQueryError(err)
	}
	cleanup := func(context.Context) { _, _ = conn.ExecContext(context.Background(), "SET SHOWPLAN_ALL OFF") }
	rs, err := newBatchResultSet([]*sql.Rows{rows}, conn, 0, nil, cleanup)
	if err != nil {
		cleanup(ctx)
		_ = rows.Close()
		_ = conn.Close()
		return nil, err
	}
	return rs, nil
}
