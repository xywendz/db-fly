package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/xywendz/db-fly/internal/domain"
)

const (
	// FileSyncState 保存设备 ID、Gist ID 与最近一次同步的校验信息。
	FileSyncState = "sync_state.json"
	// FileSyncBase 保存三方合并使用的共同祖先快照。
	FileSyncBase = "sync_base.json"
)

// SyncState 是 GitHub 同步的本地状态。access token 不在这里，而是存于加密凭证库。
type SyncState struct {
	DeviceID      string    `json:"device_id"`
	GistID        string    `json:"gist_id,omitempty"`
	Login         string    `json:"login,omitempty"`
	LastSuccessAt time.Time `json:"last_success_at,omitzero"`
	LastETag      string    `json:"last_etag,omitempty"`
	BaseHash      string    `json:"base_hash,omitempty"`
	FailedCount   int       `json:"failed_count,omitempty"`
	LastError     string    `json:"last_error,omitempty"`
	// RateLimitedUntil 是 GitHub API 限流的恢复时间；在此之前不再发起任何同步请求。
	RateLimitedUntil time.Time `json:"rate_limited_until,omitzero"`
	// SyncPasswords 控制是否把加密后的连接密码一并写入同步载荷。
	SyncPasswords bool `json:"sync_passwords,omitempty"`
}

// AddSyncTombstone 记录一条删除标记（同 ID 重复删除时保留较新时间）。
func AddSyncTombstone(cfg *Config, kind domain.SyncTombstoneKind, id string, at time.Time) {
	if id == "" || at.IsZero() {
		return
	}
	for i := range cfg.SyncTombstones {
		if cfg.SyncTombstones[i].Kind == kind && cfg.SyncTombstones[i].ID == id {
			if at.After(cfg.SyncTombstones[i].DeletedAt) {
				cfg.SyncTombstones[i].DeletedAt = at
			}
			return
		}
	}
	cfg.SyncTombstones = append(cfg.SyncTombstones, domain.SyncTombstone{Kind: kind, ID: id, DeletedAt: at})
}

// PruneSyncTombstones 清除超过 90 天的删除标记，避免配置无限增长。
func PruneSyncTombstones(cfg *Config, now time.Time) {
	kept := cfg.SyncTombstones[:0]
	for _, t := range cfg.SyncTombstones {
		if now.Sub(t.DeletedAt) <= 90*24*time.Hour {
			kept = append(kept, t)
		}
	}
	cfg.SyncTombstones = kept
}

// SyncStateStore 用两个独立文件持久化同步状态与基线快照。
type SyncStateStore struct {
	statePath string
	basePath  string
	mu        sync.Mutex
}

// NewSyncStateStore 在数据目录下创建同步状态存储。
func NewSyncStateStore(dir string) *SyncStateStore {
	return &SyncStateStore{
		statePath: filepath.Join(dir, FileSyncState),
		basePath:  filepath.Join(dir, FileSyncBase),
	}
}

func newDeviceID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("dev_%d", time.Now().UnixNano())
	}
	return "dev_" + hex.EncodeToString(b[:])
}

// Load 读取同步状态；首次运行时生成稳定的设备 ID。
func (s *SyncStateStore) Load() (SyncState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var state SyncState
	b, err := os.ReadFile(s.statePath)
	if errors.Is(err, os.ErrNotExist) {
		state.DeviceID = newDeviceID()
		if b, err := json.MarshalIndent(state, "", "  "); err == nil {
			_ = writeFileAtomic(s.statePath, append(b, '\n'))
		}
		return state, nil
	}
	if err != nil {
		return state, fmt.Errorf("读取同步状态失败: %w", err)
	}
	if err := json.Unmarshal(b, &state); err != nil {
		return state, fmt.Errorf("同步状态格式错误 (%s): %w", s.statePath, err)
	}
	if state.DeviceID == "" {
		state.DeviceID = newDeviceID()
	}
	return state, nil
}

// Save 原子写入同步状态。
func (s *SyncStateStore) Save(state SyncState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(s.statePath, append(b, '\n'))
}

// LoadBase 读取三方合并基线。
func (s *SyncStateStore) LoadBase() (domain.SyncPayload, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	b, err := os.ReadFile(s.basePath)
	if errors.Is(err, os.ErrNotExist) {
		return domain.EmptySyncPayload(), nil
	}
	if err != nil {
		return domain.SyncPayload{}, fmt.Errorf("读取同步基线失败: %w", err)
	}
	var payload domain.SyncPayload
	if err := json.Unmarshal(b, &payload); err != nil {
		return domain.SyncPayload{}, fmt.Errorf("同步基线格式错误 (%s): %w", s.basePath, err)
	}
	if payload.Schema != domain.SyncSchemaVersion {
		return domain.EmptySyncPayload(), nil
	}
	return domain.SanitizeForSync(payload), nil
}

// SaveBase 原子写入三方合并基线。
func (s *SyncStateStore) SaveBase(payload domain.SyncPayload) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	clean := domain.SanitizeForSync(payload)
	b, err := json.MarshalIndent(clean, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(s.basePath, append(b, '\n'))
}
