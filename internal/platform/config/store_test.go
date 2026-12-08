package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xywendz/db-fly/internal/domain"
)

func TestSavedQueryAndHistoryPersistence(t *testing.T) {
	dir := t.TempDir()
	store, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	UpsertSavedQuery(cfg, SavedQuery{
		ID: "q1", Name: "daily", Text: "SELECT 1",
		Language: "sql", UpdatedAt: time.Now(),
	})
	if err := store.Save(cfg); err != nil {
		t.Fatal(err)
	}

	history := NewHistoryStore(dir)
	var items []QueryHistoryEntry
	for i := 0; i < 3; i++ {
		items = AppendHistoryEntries(items, QueryHistoryEntry{
			ID: fmt.Sprintf("h%d", i), Action: "query",
			Text: fmt.Sprintf("SELECT %d", i), At: time.Now(),
		}, 2)
	}
	if err := history.Save(items); err != nil {
		t.Fatal(err)
	}

	reloaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.SavedQueries) != 1 || reloaded.SavedQueries[0].Text != "SELECT 1" {
		t.Fatalf("收藏未持久化: %+v", reloaded.SavedQueries)
	}
	if !RemoveSavedQuery(reloaded, "daily") {
		t.Fatal("按名称删除收藏失败")
	}
	if RemoveSavedQuery(reloaded, "q1") {
		t.Fatal("重复删除应返回 false")
	}

	historyItems, err := history.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(historyItems) != 2 || historyItems[0].ID != "h2" {
		t.Fatalf("历史上限/顺序错误: %+v", historyItems)
	}
	b, err := os.ReadFile(store.Path())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "query_history") {
		t.Fatal("config.json 不应再写入查询历史")
	}
}

func TestHistoryMigratesFromLegacyConfig(t *testing.T) {
	dir := t.TempDir()
	legacy := Default()
	legacy.QueryHistory = []QueryHistoryEntry{{ID: "old1", Text: "SELECT 1", At: time.Now()}}
	b, err := json.MarshalIndent(legacy, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}

	store, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.QueryHistory) != 0 {
		t.Fatalf("迁移后 config.json 不应保留历史: %+v", cfg.QueryHistory)
	}
	items, err := NewHistoryStore(dir).Load()
	if err != nil || len(items) != 1 || items[0].ID != "old1" {
		t.Fatalf("历史迁移失败: %+v / %v", items, err)
	}

	// 再次初始化不应重复迁移，也不能覆盖独立文件中的历史。
	if _, err := New(dir); err != nil {
		t.Fatal(err)
	}
	items, err = NewHistoryStore(dir).Load()
	if err != nil || len(items) != 1 || items[0].ID != "old1" {
		t.Fatalf("重复迁移应幂等: %+v / %v", items, err)
	}
}

func TestUpsertSavedQueryByName(t *testing.T) {
	cfg := Default()
	UpsertSavedQuery(cfg, SavedQuery{ID: "q1", Name: "same", Text: "SELECT 1"})
	UpsertSavedQuery(cfg, SavedQuery{ID: "q1", Name: "same", Text: "SELECT 2"})
	if len(cfg.SavedQueries) != 1 || cfg.SavedQueries[0].Text != "SELECT 2" {
		t.Fatalf("按 ID 更新失败: %+v", cfg.SavedQueries)
	}
	UpsertSavedQuery(cfg, SavedQuery{ID: "q2", Name: "same", Text: "SELECT 3"})
	if len(cfg.SavedQueries) != 1 || cfg.SavedQueries[0].ID != "q2" {
		t.Fatalf("按名称更新失败: %+v", cfg.SavedQueries)
	}
}

func TestAppendHistoryKeepsNewestFirst(t *testing.T) {
	cfg := Default()
	for i := 0; i < 5; i++ {
		AppendHistory(cfg, QueryHistoryEntry{ID: fmt.Sprintf("h%d", i)}, 3)
	}
	if len(cfg.QueryHistory) != 3 || cfg.QueryHistory[0].ID != "h4" || cfg.QueryHistory[2].ID != "h2" {
		t.Fatalf("历史裁剪错误: %+v", cfg.QueryHistory)
	}
}

// TestDefaultDirMigratesLegacy 保证旧 ~/.dbclient 会被迁移到 ~/.db-fly。
func TestDefaultDirMigratesLegacy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home) // Windows
	t.Setenv("HOME", home)        // Linux / macOS
	want := filepath.Join(home, ".db-fly")

	dir, err := DefaultDir()
	if err != nil {
		t.Fatal(err)
	}
	if dir != want {
		t.Fatalf("默认目录错误: got %q want %q", dir, want)
	}

	legacy := filepath.Join(home, ".dbclient")
	if err := os.Mkdir(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacy, "config.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	dir, err = DefaultDir()
	if err != nil {
		t.Fatal(err)
	}
	if dir != want {
		t.Fatalf("迁移后目录错误: got %q want %q", dir, want)
	}
	if _, err := os.Stat(legacy); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("旧目录应已迁移: stat legacy = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "config.json")); err != nil {
		t.Fatalf("迁移后文件丢失: %v", err)
	}

	dir, err = DefaultDir()
	if err != nil {
		t.Fatal(err)
	}
	if dir != want {
		t.Fatalf("新目录存在时应保持不变: got %q want %q", dir, want)
	}
}

func TestCollectConnectionGroupsBackfillsLegacy(t *testing.T) {
	cfg := Default()
	// 显式列表决定顺序；连接上引用但未登记的分组按名称排序追加。
	cfg.ConnectionGroups = []string{"生产", "  ", "生产"}
	cfg.Connections = []domain.ConnectionConfig{
		{ID: "a", Name: "a", Group: "测试"},
		{ID: "b", Name: "b", Group: "生产"},
		{ID: "c", Name: "c"},
		{ID: "d", Name: "d", Group: "预发"},
	}
	got := CollectConnectionGroups(cfg)
	want := []string{"生产", "测试", "预发"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("分组收集错误: got %v want %v", got, want)
	}
}

func TestConnectionGroupMutations(t *testing.T) {
	cfg := Default()
	cfg.Connections = []domain.ConnectionConfig{
		{ID: "a", Name: "a", Group: "生产"},
		{ID: "b", Name: "b", Group: "生产"},
		{ID: "c", Name: "c"},
	}
	EnsureConnectionGroups(cfg)
	if !HasConnectionGroup(cfg, "生产") {
		t.Fatalf("应补齐连接引用的分组: %v", cfg.ConnectionGroups)
	}
	if AddConnectionGroup(cfg, "生产") {
		t.Fatal("重复添加分组应返回 false")
	}
	if !AddConnectionGroup(cfg, "测试") {
		t.Fatal("新增分组失败")
	}
	if len(cfg.ConnectionGroups) != 2 {
		t.Fatalf("分组数量错误: %v", cfg.ConnectionGroups)
	}

	// 重命名：组内连接跟随；目标名已存在时拒绝。
	if RenameConnectionGroup(cfg, "生产", "测试") {
		t.Fatal("重命名到已存在的分组应失败")
	}
	if !RenameConnectionGroup(cfg, "生产", "线上") {
		t.Fatal("重命名分组失败")
	}
	if cfg.Connections[0].Group != "线上" || cfg.Connections[1].Group != "线上" {
		t.Fatalf("组内连接未跟随重命名: %+v", cfg.Connections)
	}
	if !HasConnectionGroup(cfg, "线上") || HasConnectionGroup(cfg, "生产") {
		t.Fatalf("分组列表未更新: %v", cfg.ConnectionGroups)
	}

	// 排序：上移 / 下移与越界。
	if !MoveConnectionGroup(cfg, "测试", -1) || cfg.ConnectionGroups[0] != "测试" {
		t.Fatalf("上移失败: %v", cfg.ConnectionGroups)
	}
	if MoveConnectionGroup(cfg, "测试", -1) {
		t.Fatal("越界上移应返回 false")
	}
	if !MoveConnectionGroup(cfg, "测试", 1) || cfg.ConnectionGroups[1] != "测试" {
		t.Fatalf("下移失败: %v", cfg.ConnectionGroups)
	}

	// 移动连接：空分组名表示移出分组。
	if !SetConnectionGroup(cfg, "a", "") || cfg.Connections[0].Group != "" {
		t.Fatal("移出分组失败")
	}
	if CountConnectionGroup(cfg, "线上") != 1 {
		t.Fatalf("分组计数错误: %d", CountConnectionGroup(cfg, "线上"))
	}

	// 删除分组：连接回落为未分组，连接本身保留。
	if !RemoveConnectionGroup(cfg, "线上") {
		t.Fatal("删除分组失败")
	}
	if cfg.Connections[1].Group != "" {
		t.Fatalf("删除分组后连接应回落为未分组: %+v", cfg.Connections[1])
	}
	if len(cfg.Connections) != 3 {
		t.Fatalf("删除分组不应删除连接: %d", len(cfg.Connections))
	}
	if RemoveConnectionGroup(cfg, "线上") {
		t.Fatal("重复删除分组应返回 false")
	}
}

func TestConnectionGroupsPersistence(t *testing.T) {
	dir := t.TempDir()
	store, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	AddConnectionGroup(cfg, "生产环境")
	UpsertConnection(cfg, domain.ConnectionConfig{ID: "c1", Name: "c1", Group: "生产环境"})
	if err := store.Save(cfg); err != nil {
		t.Fatal(err)
	}

	reloaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.ConnectionGroups) != 1 || reloaded.ConnectionGroups[0] != "生产环境" {
		t.Fatalf("分组未持久化: %v", reloaded.ConnectionGroups)
	}
	if reloaded.Connections[0].Group != "生产环境" {
		t.Fatalf("连接的所属分组未持久化: %+v", reloaded.Connections[0])
	}
}
