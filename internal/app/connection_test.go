package app

import (
	"testing"

	"github.com/xywendz/db-fly/internal/domain"
)

func TestValidateConnectionFileBasedHostOptional(t *testing.T) {
	// SQLite 留空 Host（params.file 也为空）即内存库，应通过校验。
	ok := domain.ConnectionConfig{Name: "mem", Kind: domain.KindSQLite, Port: 0}
	if err := ValidateConnection(ok); err != nil {
		t.Fatalf("SQLite 空 Host 应允许（内存库）: %v", err)
	}
	// SQLite 有文件路径时同样通过。
	ok.Host = "D:/data/app.db"
	if err := ValidateConnection(ok); err != nil {
		t.Fatalf("SQLite 有文件路径应通过: %v", err)
	}
	// 非文件型数据库仍必须有 Host。
	bad := domain.ConnectionConfig{Name: "mysql", Kind: domain.KindMySQL, Port: 3306}
	if err := ValidateConnection(bad); err == nil {
		t.Fatal("非文件型数据库空 Host 应被拒绝")
	}
	// 非文件型数据库的端口校验保持不变。
	bad.Host = "127.0.0.1"
	bad.Port = 0
	if err := ValidateConnection(bad); err == nil {
		t.Fatal("端口非法应被拒绝")
	}
}
