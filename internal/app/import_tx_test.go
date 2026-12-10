package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xywendz/db-fly/internal/domain"
)

// txQueryExecutor 记录事务批量执行的调用，用于验证「整篇脚本一个事务」。
type txQueryExecutor struct {
	domain.QueryExecutor
	calls      int
	statements []string
	database   string
	execCount  int // 退化为逐条执行时才会增加
	failAt     int // >0 时在第 N 条语句失败
	err        error
}

func (e *txQueryExecutor) Exec(_ context.Context, statement, _ string) (domain.ExecResult, error) {
	e.execCount++
	return domain.ExecResult{Statement: statement}, nil
}

func (e *txQueryExecutor) ExecInTransaction(_ context.Context, statements []string, database string,
	onBefore func(index int, statement string)) (domain.TxExecResult, error) {
	e.calls++
	e.statements = append(e.statements, statements...)
	e.database = database
	result := domain.TxExecResult{}
	for i, stmt := range statements {
		// 与 sqlkit 实现一致：先上报「正在执行」，再执行语句。
		if onBefore != nil {
			onBefore(i+1, stmt)
		}
		if e.failAt == i+1 {
			return result, e.err
		}
		result.Statements = append(result.Statements, stmt)
		result.Applied++
	}
	return result, nil
}

func txCaps() domain.CapabilitySet {
	caps := editCaps()
	caps[domain.CapTransactions] = true
	return caps
}

func TestImportSQLSingleTransaction(t *testing.T) {
	ctx := context.Background()
	a, conn := newM5App(t)
	exec := &txQueryExecutor{}
	a.sessions[conn.ID] = &testSession{caps: txCaps(), query: exec}
	path := filepath.Join(t.TempDir(), "script.sql")
	if err := os.WriteFile(path,
		[]byte("INSERT INTO t VALUES (1);\nINSERT INTO t VALUES (2);\nINSERT INTO t VALUES (3);\n"),
		0o600); err != nil {
		t.Fatal(err)
	}

	var progresses []ImportProgress
	out, err := a.ImportFile(ctx, conn.Name, domain.ObjectRef{Database: "db"}, path, ImportOptions{
		Transaction: true,
		JobID:       "job-tx",
		OnProgress: func(p ImportProgress) {
			progresses = append(progresses, p)
		},
	})
	if err != nil || out.Result.Applied != 3 {
		t.Fatalf("事务导入失败: %+v / %v", out, err)
	}
	if exec.calls != 1 || exec.execCount != 0 {
		t.Fatalf("整篇脚本应只开一个事务: calls=%d exec=%d", exec.calls, exec.execCount)
	}
	if len(exec.statements) != 3 || exec.database != "db" {
		t.Fatalf("事务内语句或库上下文错误: %#v / %q", exec.statements, exec.database)
	}
	// 逐条上报执行事件（历史滚动显示的数据源），最后一条为完成事件。
	if len(progresses) != 5 {
		t.Fatalf("进度事件数量错误: %d", len(progresses))
	}
	for i := 1; i <= 3; i++ {
		if progresses[i].Stage != ImportProgressExecuting || progresses[i].Index != i ||
			progresses[i].Applied != i-1 {
			t.Fatalf("第 %d 个执行事件错误: %+v", i, progresses[i])
		}
	}
	if last := progresses[4]; last.Stage != ImportProgressSucceeded || last.Applied != 3 {
		t.Fatalf("完成事件错误: %+v", last)
	}
}

func TestImportSQLTransactionRollback(t *testing.T) {
	ctx := context.Background()
	a, conn := newM5App(t)
	exec := &txQueryExecutor{failAt: 2, err: fmt.Errorf("boom")}
	a.sessions[conn.ID] = &testSession{caps: txCaps(), query: exec}
	path := filepath.Join(t.TempDir(), "script.sql")
	if err := os.WriteFile(path, []byte("INSERT INTO t VALUES (1);\nINSERT INTO t VALUES (2);\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var progresses []ImportProgress
	out, err := a.ImportFile(ctx, conn.Name, domain.ObjectRef{Database: "db"}, path, ImportOptions{
		Transaction: true,
		OnProgress: func(p ImportProgress) {
			progresses = append(progresses, p)
		},
	})
	if err == nil || !strings.Contains(err.Error(), "已整体回滚") {
		t.Fatalf("失败应提示整体回滚: %v", err)
	}
	if out.Result.Applied != 0 {
		t.Fatalf("回滚后不应有任何已应用条数: %+v", out.Result)
	}
	failed := progresses[len(progresses)-1]
	if failed.Stage != ImportProgressFailed || failed.Index != 2 || failed.Applied != 0 {
		t.Fatalf("失败事件错误: %+v", failed)
	}
	if !strings.Contains(failed.Error, "第 2 条语句执行失败") {
		t.Fatalf("失败事件缺少语句序号: %+v", failed)
	}
}

func TestImportFileStructuredSingleTransaction(t *testing.T) {
	ctx := context.Background()
	a, conn := newM5App(t)
	editor := &testDataEditor{}
	a.sessions[conn.ID] = &testSession{caps: txCaps(), data: editor, meta: &testMetadata{}}
	ref := domain.ObjectRef{Database: "db", Name: "t"}
	path := filepath.Join(t.TempDir(), "rows.csv")
	if err := os.WriteFile(path, []byte("id,name\n1,alice\n2,bob\n3,carl\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := a.ImportFile(ctx, conn.Name, ref, path, ImportOptions{
		HasHeader: true, BatchSize: 1, Transaction: true,
	})
	if err != nil || out.Result.Applied != 3 {
		t.Fatalf("事务导入失败: %+v / %v", out, err)
	}
	if len(editor.applied) != 1 {
		t.Fatalf("整个文件应合并为一次回写请求: %d", len(editor.applied))
	}
	if req := editor.applied[0]; !req.Transaction || len(req.Edits) != 3 {
		t.Fatalf("回写请求未开启事务或行数不足: %+v", req)
	}
}

func TestImportFileStructuredBatchesWithoutTransactionCap(t *testing.T) {
	ctx := context.Background()
	a, conn := newM5App(t)
	editor := &testDataEditor{}
	// editCaps 未声明 CapTransactions：保持按批提交。
	a.sessions[conn.ID] = &testSession{caps: editCaps(), data: editor, meta: &testMetadata{}}
	ref := domain.ObjectRef{Database: "db", Name: "t"}
	path := filepath.Join(t.TempDir(), "rows.csv")
	if err := os.WriteFile(path, []byte("id,name\n1,alice\n2,bob\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := a.ImportFile(ctx, conn.Name, ref, path,
		ImportOptions{HasHeader: true, BatchSize: 1, Transaction: true}); err != nil {
		t.Fatal(err)
	}
	if len(editor.applied) != 2 || !editor.applied[0].Transaction {
		t.Fatalf("无事务能力的模块应退化为按批提交: %+v", editor.applied)
	}
}
