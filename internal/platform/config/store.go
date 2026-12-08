// Package config 负责连接配置、偏好设置与查询脚本的本地持久化。
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/xywendz/db-fly/internal/domain"
)

// Preferences 是跨 GUI / CLI 共享的用户偏好。
type Preferences struct {
	MaxRows          int    `json:"max_rows"`
	Theme            string `json:"theme"`
	Language         string `json:"language"`
	ConfirmDangerous bool   `json:"confirm_dangerous"`
}

// SavedQuery 是收藏的查询脚本。Language/Collection 让收藏可跨 SQL 与 MongoDB 复用。
// Folder 支持目录分组；Kind 标注数据库类型（mysql/redis 等），便于直观区分。
type SavedQuery struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Folder     string    `json:"folder,omitempty"`
	Kind       string    `json:"kind,omitempty"`
	Connection string    `json:"connection,omitempty"`
	Database   string    `json:"database,omitempty"`
	Collection string    `json:"collection,omitempty"`
	Language   string    `json:"language,omitempty"`
	Text       string    `json:"text"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// QueryHistoryEntry 是一条本地查询历史（与脱敏的审计日志互补，保存完整语句便于重放）。
type QueryHistoryEntry struct {
	ID         string    `json:"id"`
	At         time.Time `json:"at"`
	Connection string    `json:"connection,omitempty"`
	Kind       string    `json:"kind,omitempty"`
	Action     string    `json:"action,omitempty"`
	Database   string    `json:"database,omitempty"`
	Collection string    `json:"collection,omitempty"`
	Language   string    `json:"language,omitempty"`
	Text       string    `json:"text,omitempty"`
	Rows       int64     `json:"rows,omitempty"`
	DurationMs int64     `json:"duration_ms,omitempty"`
	OK         bool      `json:"ok"`
	Error      string    `json:"error,omitempty"`
}

// Config 是配置文件的根结构。凭证不在此文件中。
type Config struct {
	Version     int                       `json:"version"`
	Connections []domain.ConnectionConfig `json:"connections"`
	Preferences Preferences               `json:"preferences"`
	// ConnectionGroups 是连接分组的有序名称列表，顺序即资源管理器展示顺序。
	// 连接通过 ConnectionConfig.Group 引用分组名；空值表示不属于任何分组（直接显示在根层级）。
	// 旧配置中仅由连接引用的分组会在读取时自动补齐。
	ConnectionGroups []string `json:"connection_groups,omitempty"`
	// SavedFolders 是收藏目录；旧配置中仅由收藏引用的目录会在读取时自动补齐。
	SavedFolders []string     `json:"saved_folders,omitempty"`
	SavedQueries []SavedQuery `json:"saved_queries,omitempty"`
	// SyncTombstones 记录跨设备同步时的删除标记，避免已删除项被对端重新推回。
	SyncTombstones []domain.SyncTombstone `json:"sync_tombstones,omitempty"`
	// QueryHistory 仅用于兼容旧版 config.json；新数据一律写入 history.json。
	QueryHistory []QueryHistoryEntry `json:"query_history,omitempty"`
}

// Default 返回带默认偏好的空白配置。
func Default() *Config {
	return &Config{
		Version: 1,
		Preferences: Preferences{
			MaxRows:          domain.DefaultMaxRows,
			Theme:            "system",
			Language:         "zh-CN",
			ConfirmDangerous: true,
		},
	}
}

// Store 是配置持久化端口，便于后续替换为 SQLite 实现。
type Store interface {
	Load() (*Config, error)
	Save(cfg *Config) error
	Path() string
}

// HistoryStore 是查询历史的独立持久化端口。历史高频写入，单独存文件可避免
// 每次查询都重写连接、收藏与偏好所在的 config.json。
type HistoryStore interface {
	Load() ([]QueryHistoryEntry, error)
	Save(items []QueryHistoryEntry) error
	Path() string
}

// FileStore 使用 JSON 文件持久化配置。
type FileStore struct {
	path string
	mu   sync.Mutex
}

// DefaultDir 返回默认数据目录 ~/.db-fly。
// 兼容升级：若旧版 ~/.dbclient 存在而新目录尚不存在，则把旧目录整体迁移到
// ~/.db-fly，避免已有连接配置与凭证库丢失，同时保证所有入口使用同一目录。
func DefaultDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("无法获取用户目录: %w", err)
	}
	dir := filepath.Join(home, ".db-fly")
	if _, err := os.Stat(dir); err == nil {
		return dir, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("检查数据目录失败: %w", err)
	}

	legacy := filepath.Join(home, ".dbclient")
	if info, err := os.Stat(legacy); err == nil && info.IsDir() {
		if err := os.Rename(legacy, dir); err != nil {
			// 另一个进程可能刚完成迁移；重新检查目标目录即可。
			if _, statErr := os.Stat(dir); statErr == nil {
				return dir, nil
			}
			return "", fmt.Errorf("迁移旧数据目录 %s 到 %s 失败: %w", legacy, dir, err)
		}
	}
	return dir, nil
}

// New 创建配置存储；dir 为空时使用默认目录。
func New(dir string) (*FileStore, error) {
	if dir == "" {
		var err error
		if dir, err = DefaultDir(); err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("创建配置目录失败: %w", err)
	}
	s := &FileStore{path: filepath.Join(dir, "config.json")}
	if err := s.migrateHistoryToFile(); err != nil {
		return nil, fmt.Errorf("迁移查询历史失败: %w", err)
	}
	return s, nil
}

func (s *FileStore) Path() string { return s.path }

func (s *FileStore) Load() (*Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return Default(), nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取配置失败: %w", err)
	}
	cfg := Default()
	if err := json.Unmarshal(b, cfg); err != nil {
		return nil, fmt.Errorf("配置格式错误 (%s): %w", s.path, err)
	}
	if cfg.Preferences.MaxRows <= 0 {
		cfg.Preferences.MaxRows = domain.DefaultMaxRows
	}
	return cfg, nil
}

func (s *FileStore) Save(cfg *Config) error {
	if cfg == nil {
		return errors.New("配置为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	// 查询历史已拆到 history.json；即使调用方持有旧结构也不再写回 config.json。
	clean := *cfg
	clean.QueryHistory = nil
	b, err := json.MarshalIndent(&clean, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return os.WriteFile(s.path, b, 0o600)
}

func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// HistoryFileStore 用 history.json 独立持久化查询历史。
// 高频历史写入不再触碰连接、收藏与偏好所在的 config.json。
type HistoryFileStore struct {
	path string
	mu   sync.Mutex
}

// NewHistoryStore 创建查询历史存储；dir 为空时回退到默认数据目录。
func NewHistoryStore(dir string) *HistoryFileStore {
	if dir == "" {
		if resolved, err := DefaultDir(); err == nil {
			dir = resolved
		} else {
			dir = "."
		}
	}
	return &HistoryFileStore{path: filepath.Join(dir, "history.json")}
}

func (s *HistoryFileStore) Path() string { return s.path }

func (s *HistoryFileStore) Load() ([]QueryHistoryEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return []QueryHistoryEntry{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取查询历史失败: %w", err)
	}
	var items []QueryHistoryEntry
	if err := json.Unmarshal(b, &items); err != nil {
		return nil, fmt.Errorf("查询历史格式错误 (%s): %w", s.path, err)
	}
	if items == nil {
		items = []QueryHistoryEntry{}
	}
	return items, nil
}

func (s *HistoryFileStore) Save(items []QueryHistoryEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if items == nil {
		items = []QueryHistoryEntry{}
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("创建查询历史目录失败: %w", err)
	}
	b, err := json.MarshalIndent(items, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return writeFileAtomic(s.path, b)
}

// migrateHistoryToFile 把旧版 config.json 中的 query_history 一次性迁到 history.json，
// 并从 config.json 中清除该字段，避免后续配置保存再次带回历史数据。
func (s *FileStore) migrateHistoryToFile() error {
	cfg, err := s.Load()
	if err != nil {
		return err
	}
	if len(cfg.QueryHistory) == 0 {
		return nil
	}
	history := NewHistoryStore(filepath.Dir(s.path))
	existing, err := history.Load()
	if err != nil {
		return err
	}
	if len(existing) == 0 {
		if err := history.Save(cfg.QueryHistory); err != nil {
			return err
		}
	}
	cfg.QueryHistory = nil
	return s.Save(cfg)
}

// FindConnection 按名称或 ID 查找连接配置。
func FindConnection(cfg *Config, nameOrID string) (domain.ConnectionConfig, bool) {
	for _, c := range cfg.Connections {
		if c.Name == nameOrID || c.ID == nameOrID {
			return c, true
		}
	}
	return domain.ConnectionConfig{}, false
}

// UpsertConnection 新增或更新连接配置。
func UpsertConnection(cfg *Config, c domain.ConnectionConfig) {
	for i := range cfg.Connections {
		if cfg.Connections[i].ID == c.ID {
			cfg.Connections[i] = c
			return
		}
	}
	cfg.Connections = append(cfg.Connections, c)
}

// RemoveConnection 删除指定连接配置。
func RemoveConnection(cfg *Config, id string) bool {
	for i := range cfg.Connections {
		if cfg.Connections[i].ID == id {
			cfg.Connections = append(cfg.Connections[:i], cfg.Connections[i+1:]...)
			return true
		}
	}
	return false
}

// ===== 连接分组 =====

// CollectConnectionGroups 返回有序、去重的连接分组列表。
// 显式列表决定顺序；连接上引用但未登记的分组（改造前的旧配置）按名称排序追加到末尾，
// 使旧配置无需迁移脚本即可获得分组视图。
func CollectConnectionGroups(cfg *Config) []string {
	out := make([]string, 0, len(cfg.ConnectionGroups))
	seen := make(map[string]struct{}, cap(out))
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	for _, name := range cfg.ConnectionGroups {
		add(name)
	}
	var implicit []string
	for _, c := range cfg.Connections {
		name := strings.TrimSpace(c.Group)
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		implicit = append(implicit, name)
	}
	sort.Strings(implicit)
	for _, name := range implicit {
		add(name)
	}
	return out
}

// EnsureConnectionGroups 把旧配置中隐含的分组写回分组列表。
func EnsureConnectionGroups(cfg *Config) {
	cfg.ConnectionGroups = CollectConnectionGroups(cfg)
}

// HasConnectionGroup 判断分组是否存在（调用前应先 EnsureConnectionGroups）。
func HasConnectionGroup(cfg *Config, name string) bool {
	for _, g := range cfg.ConnectionGroups {
		if g == name {
			return true
		}
	}
	return false
}

// AddConnectionGroup 追加分组到列表末尾；已存在时不重复添加。
func AddConnectionGroup(cfg *Config, name string) bool {
	if HasConnectionGroup(cfg, name) {
		return false
	}
	cfg.ConnectionGroups = append(cfg.ConnectionGroups, name)
	return true
}

// RenameConnectionGroup 重命名分组，并把组内连接的引用迁移到新名称。
// 旧名不存在时返回 false；新名已存在时不做任何修改，避免两个分组被合并。
func RenameConnectionGroup(cfg *Config, oldName, newName string) bool {
	if oldName == newName || HasConnectionGroup(cfg, newName) {
		return false
	}
	found := false
	for i := range cfg.ConnectionGroups {
		if cfg.ConnectionGroups[i] == oldName {
			cfg.ConnectionGroups[i] = newName
			found = true
			break
		}
	}
	if !found {
		return false
	}
	for i := range cfg.Connections {
		if cfg.Connections[i].Group == oldName {
			cfg.Connections[i].Group = newName
		}
	}
	return true
}

// RemoveConnectionGroup 删除分组，并把组内连接回落为「未分组」（连接本身保留）。
func RemoveConnectionGroup(cfg *Config, name string) bool {
	found := false
	kept := cfg.ConnectionGroups[:0]
	for _, g := range cfg.ConnectionGroups {
		if g == name {
			found = true
			continue
		}
		kept = append(kept, g)
	}
	cfg.ConnectionGroups = kept
	if !found {
		return false
	}
	for i := range cfg.Connections {
		if cfg.Connections[i].Group == name {
			cfg.Connections[i].Group = ""
		}
	}
	return true
}

// MoveConnectionGroup 把分组在列表中上移（delta<0）或下移（delta>0）。
// 越界或分组不存在时返回 false，调用方据此刷新为最新顺序。
func MoveConnectionGroup(cfg *Config, name string, delta int) bool {
	idx := -1
	for i, g := range cfg.ConnectionGroups {
		if g == name {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false
	}
	target := idx + delta
	if target < 0 || target >= len(cfg.ConnectionGroups) {
		return false
	}
	cfg.ConnectionGroups[idx], cfg.ConnectionGroups[target] = cfg.ConnectionGroups[target], cfg.ConnectionGroups[idx]
	return true
}

// SetConnectionGroup 把指定连接移入分组；group 为空表示移出分组。
func SetConnectionGroup(cfg *Config, id, group string) bool {
	for i := range cfg.Connections {
		if cfg.Connections[i].ID == id {
			cfg.Connections[i].Group = group
			return true
		}
	}
	return false
}

// CountConnectionGroup 返回分组内的连接数量。
func CountConnectionGroup(cfg *Config, name string) int {
	n := 0
	for _, c := range cfg.Connections {
		if c.Group == name {
			n++
		}
	}
	return n
}

// CollectSavedFolders 返回去重排序后的目录列表，包含旧配置中仅由收藏引用的目录。
func CollectSavedFolders(cfg *Config) []string {
	out := make([]string, 0, len(cfg.SavedFolders)+len(cfg.SavedQueries))
	seen := make(map[string]struct{}, cap(out))
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	for _, name := range cfg.SavedFolders {
		add(name)
	}
	for _, q := range cfg.SavedQueries {
		add(q.Folder)
	}
	sort.Strings(out)
	return out
}

// EnsureSavedFolders 把旧配置中隐含的目录写回目录列表。
func EnsureSavedFolders(cfg *Config) {
	cfg.SavedFolders = CollectSavedFolders(cfg)
}

// HasSavedFolder 判断目录是否存在。
func HasSavedFolder(cfg *Config, name string) bool {
	for _, f := range cfg.SavedFolders {
		if f == name {
			return true
		}
	}
	return false
}

// AddSavedFolder 新增目录；已存在时不重复添加。
func AddSavedFolder(cfg *Config, name string) bool {
	if HasSavedFolder(cfg, name) {
		return false
	}
	cfg.SavedFolders = append(cfg.SavedFolders, name)
	return true
}

// RenameSavedFolder 重命名目录，并把该目录下的收藏迁移到新名称。
func RenameSavedFolder(cfg *Config, oldName, newName string) bool {
	found := false
	for i := range cfg.SavedFolders {
		if cfg.SavedFolders[i] == oldName {
			cfg.SavedFolders[i] = newName
			found = true
		}
	}
	if found {
		for i := range cfg.SavedQueries {
			if cfg.SavedQueries[i].Folder == oldName {
				cfg.SavedQueries[i].Folder = newName
			}
		}
	}
	return found
}

// RemoveSavedFolder 删除目录，并把该目录下的收藏移回根目录（不删除收藏本身）。
func RemoveSavedFolder(cfg *Config, name string) bool {
	found := false
	kept := cfg.SavedFolders[:0]
	for _, f := range cfg.SavedFolders {
		if f == name {
			found = true
			continue
		}
		kept = append(kept, f)
	}
	cfg.SavedFolders = kept
	if found {
		for i := range cfg.SavedQueries {
			if cfg.SavedQueries[i].Folder == name {
				cfg.SavedQueries[i].Folder = ""
			}
		}
	}
	return found
}

// UpsertSavedQuery 按 ID 或（目录+名称）新增/更新收藏，目录内名称唯一。
func UpsertSavedQuery(cfg *Config, q SavedQuery) {
	for i := range cfg.SavedQueries {
		if cfg.SavedQueries[i].ID == q.ID ||
			(cfg.SavedQueries[i].Folder == q.Folder && cfg.SavedQueries[i].Name == q.Name) {
			cfg.SavedQueries[i] = q
			return
		}
	}
	cfg.SavedQueries = append(cfg.SavedQueries, q)
}

// RemoveSavedQuery 按 ID 或名称删除收藏。
func RemoveSavedQuery(cfg *Config, nameOrID string) bool {
	for i := range cfg.SavedQueries {
		if cfg.SavedQueries[i].ID == nameOrID || cfg.SavedQueries[i].Name == nameOrID {
			cfg.SavedQueries = append(cfg.SavedQueries[:i], cfg.SavedQueries[i+1:]...)
			return true
		}
	}
	return false
}

// AppendHistory 兼容旧调用：把一条历史写入 Config 的迁移字段。
// 新代码应使用 AppendHistoryEntries 直接操作独立历史列表。
func AppendHistory(cfg *Config, e QueryHistoryEntry, limit int) {
	cfg.QueryHistory = AppendHistoryEntries(cfg.QueryHistory, e, limit)
}

// AppendHistoryEntries 把一条历史插到最前面，并按上限裁剪（最新在前）。
func AppendHistoryEntries(items []QueryHistoryEntry, e QueryHistoryEntry, limit int) []QueryHistoryEntry {
	if limit <= 0 {
		limit = 200
	}
	out := append([]QueryHistoryEntry{e}, items...)
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}
