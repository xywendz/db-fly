package sqlkit

import (
	"context"
	"database/sql"
	"strings"

	"github.com/xywendz/db-fly/internal/domain"
)

// AcquireConn 取得一条独占连接（已切换到目标库）。事务必须绑定在同一条连接上，
// 否则 database/sql 的连接池可能把后续语句发到别的连接，事务语义立刻失效。
type AcquireConn func(ctx context.Context) (*sql.Conn, error)

// ExecInTransaction 在独占连接上开启事务并按顺序执行 statements。
// onBefore 在每条语句执行前调用（index 从 1 开始），用于「执行历史」逐条滚动显示；
// 任一条失败即回滚并返回已成功执行的语句，成功则提交。
func ExecInTransaction(ctx context.Context, acquire AcquireConn, statements []string,
	onBefore func(index int, statement string), mapErr func(error) error) (domain.TxExecResult, error) {
	result := domain.TxExecResult{}
	if len(statements) == 0 {
		return result, domain.NewError(domain.CodeValidation, "sqlkit.tx", "没有可执行的语句")
	}
	if acquire == nil {
		return result, domain.NewError(domain.CodeConnection, "sqlkit.tx", "没有可用的数据库连接")
	}
	fail := func(err error) (domain.TxExecResult, error) {
		if mapErr != nil {
			return result, mapErr(err)
		}
		return result, MapError("sqlkit.tx", err)
	}
	conn, err := acquire(ctx)
	if err != nil {
		return result, err
	}
	defer func() { _ = conn.Close() }()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fail(err)
	}
	// 提交成功后 Rollback 返回 ErrTxDone，可安全忽略。
	defer func() { _ = tx.Rollback() }()

	for i, statement := range statements {
		stmt := strings.TrimSpace(statement)
		if stmt == "" {
			continue
		}
		if onBefore != nil {
			onBefore(i+1, stmt)
		}
		r, err := tx.ExecContext(ctx, stmt)
		if err != nil {
			return fail(err)
		}
		affected, _ := r.RowsAffected()
		result.Statements = append(result.Statements, stmt)
		result.RowsAffected += affected
		result.Applied++
	}
	if err := tx.Commit(); err != nil {
		return fail(err)
	}
	return result, nil
}

// 编译期断言：通用查询执行器同样提供事务批量执行能力。
var _ domain.TxStatementRunner = QueryRunner{}
