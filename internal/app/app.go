// Package app 是 GUI 与 CLI 共用的业务用例层，只依赖 domain 端口与 platform 能力。
package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/xywendz/db-fly/internal/domain"
	"github.com/xywendz/db-fly/internal/platform/audit"
	"github.com/xywendz/db-fly/internal/platform/config"
	"github.com/xywendz/db-fly/internal/platform/credential"
	"github.com/xywendz/db-fly/internal/provider"
)

// 同步相关事件名。前端订阅后刷新界面，不需要轮询配置文件。
const (
	EventSyncState   = "sync:state"
	EventSyncApplied = "sync:applied"
)

// EventEmitter 把后端事件推送给前端；GUI 由 Wails 事件总线实现，
// B/S 模式由按用户隔离的 SSE 发射器实现。
type EventEmitter interface {
	Emit(name string, data ...any)
}

// App 聚合配置、凭证、审计与会话缓存，是所有用例的入口。
type App struct {
	Config  config.Store
	History config.HistoryStore
	Secrets credential.Store
	Audit   audit.Logger
	// Owner 标识该内核的归属用户（Web 多用户模式下由 auth.Manager 注入），
	// 用于审计日志追溯到具体账号；本地/GUI 模式为空。
	Owner string

	mu        sync.Mutex
	cfgMu     sync.Mutex
	historyMu sync.Mutex
	sessions  map[string]domain.Session
	emitter   EventEmitter
	sync      *SyncManager
}

// SetEmitter 注入事件发射器；必须在 StartSync 前调用，以便前端收到首次状态推送。
func (a *App) SetEmitter(e EventEmitter) { a.emitter = e }

func (a *App) emit(name string, data ...any) {
	if a.emitter != nil {
		a.emitter.Emit(name, data...)
	}
}

// mutateConfig 串行化「读取 → 修改 → 保存」，避免收藏与连接管理互相覆盖。
func (a *App) mutateConfig(fn func(*config.Config) error) error {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}
	if err := fn(cfg); err != nil {
		return err
	}
	return a.saveConfig(cfg)
}

// saveConfig 保存配置，并在同步数据真的变化时排一次同步。
// 所有写配置的路径都要经过这里，否则「本地改了连接/收藏」不会同步到远端；
// 是否真的触发由同步模块比对指纹决定（改主题、字号这类本机偏好不会触发）。
func (a *App) saveConfig(cfg *config.Config) error {
	if err := a.Config.Save(cfg); err != nil {
		return err
	}
	if a.sync != nil {
		a.sync.NotifyConfigSaved(cfg)
	}
	return nil
}

// mutateHistory 串行化查询历史的读改写；它与配置存储使用独立文件和独立锁。
func (a *App) mutateHistory(fn func([]config.QueryHistoryEntry) ([]config.QueryHistoryEntry, error)) error {
	a.historyMu.Lock()
	defer a.historyMu.Unlock()
	items, err := a.History.Load()
	if err != nil {
		return err
	}
	items, err = fn(items)
	if err != nil {
		return err
	}
	return a.History.Save(items)
}

// ownerAudit 在记录审计日志时自动补上操作归属人（App.Owner），
// 使数据库操作日志可追溯到具体账号，无需在每个调用点重复设置。
type ownerAudit struct {
	inner audit.Logger
	app   *App
}

func (o *ownerAudit) Path() string { return o.inner.Path() }

func (o *ownerAudit) Log(e audit.Entry) {
	if o.app != nil && o.app.Owner != "" {
		e.Owner = o.app.Owner
	}
	o.inner.Log(e)
}

// New 创建业务内核。history 可选注入；未提供时按配置目录创建 history.json。
func New(cfg config.Store, secrets credential.Store, logs audit.Logger, history ...config.HistoryStore) *App {
	if logs == nil {
		logs = audit.Nop{}
	}
	if secrets == nil {
		secrets = nopSecrets{}
	}
	var historyStore config.HistoryStore
	if len(history) > 0 && history[0] != nil {
		historyStore = history[0]
	} else {
		dir := ""
		if cfg != nil {
			dir = filepath.Dir(cfg.Path())
			if dir == "." {
				dir = ""
			}
		}
		historyStore = config.NewHistoryStore(dir)
	}
	a := &App{
		Config:   cfg,
		History:  historyStore,
		Secrets:  secrets,
		Audit:    logs,
		sessions: make(map[string]domain.Session),
	}
	// 用归属人注入器包裹真实日志器（Nop 也无害），使审计记录自动带 owner。
	a.Audit = &ownerAudit{inner: logs, app: a}
	a.sync = newSyncManager(a)
	return a
}

// NewID 生成一个本地唯一 ID。
func NewID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("id-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// Close 停止后台同步并关闭全部会话，应在程序退出时调用。
func (a *App) Close() error {
	if a.sync != nil {
		a.sync.Stop()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	var firstErr error
	for id, s := range a.sessions {
		if err := s.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		delete(a.sessions, id)
	}
	return firstErr
}

// DropSession 使某个连接的缓存会话失效（配置变更或手动断开时调用）。
func (a *App) DropSession(id string) {
	a.mu.Lock()
	s, ok := a.sessions[id]
	if ok {
		delete(a.sessions, id)
	}
	a.mu.Unlock()
	if ok {
		_ = s.Close()
	}
}

// CloseConnection 关闭指定连接的缓存会话并释放底层连接池，用于手动节省资源。
func (a *App) CloseConnection(ctx context.Context, nameOrID string) error {
	c, err := a.cfgOf(nameOrID)
	if err != nil {
		return err
	}
	a.DropSession(c.ID)
	return nil
}

// OpenConnections 返回当前已建立会话（已打开）的连接名列表，供前端资源管理器展示。
func (a *App) OpenConnections(ctx context.Context) ([]string, error) {
	a.mu.Lock()
	ids := make([]string, 0, len(a.sessions))
	for id := range a.sessions {
		ids = append(ids, id)
	}
	a.mu.Unlock()
	if len(ids) == 0 {
		return []string{}, nil
	}
	cfg, err := a.loadConfig()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(ids))
	for _, id := range ids {
		if c, ok := config.FindConnection(cfg, id); ok {
			names = append(names, c.Name)
		}
	}
	sort.Strings(names)
	return names, nil
}

func (a *App) loadConfig() (*config.Config, error) {
	return a.Config.Load()
}

func (a *App) cfgOf(nameOrID string) (domain.ConnectionConfig, error) {
	cfg, err := a.loadConfig()
	if err != nil {
		return domain.ConnectionConfig{}, err
	}
	c, ok := config.FindConnection(cfg, nameOrID)
	if !ok {
		return domain.ConnectionConfig{}, domain.NewError(domain.CodeNotFound, "connection",
			"连接 %q 不存在", nameOrID)
	}
	return c, nil
}

func (a *App) withPassword(c domain.ConnectionConfig) (domain.ConnectionConfig, error) {
	pw, err := a.Secrets.Get(c.SecretKey())
	if errors.Is(err, credential.ErrNotFound) {
		c.Password = ""
		return c, nil
	}
	if err != nil {
		return c, domain.WrapError(domain.CodePermission, "credential", err,
			"读取连接 %q 的凭证失败", c.Name)
	}
	c.Password = pw
	return c, nil
}

// Session 取得（或懒建立）一个连接会话。相同连接复用同一个会话与连接池。
func (a *App) Session(ctx context.Context, nameOrID string) (domain.Session, error) {
	c, err := a.cfgOf(nameOrID)
	if err != nil {
		return nil, err
	}

	a.mu.Lock()
	if s, ok := a.sessions[c.ID]; ok {
		a.mu.Unlock()
		return s, nil
	}
	a.mu.Unlock()

	full, err := a.withPassword(c)
	if err != nil {
		return nil, err
	}
	full = a.resolveSQLiteHost(full)
	openCtx, cancel := context.WithTimeout(ctx, full.EffectiveTimeout())
	defer cancel()

	s, err := provider.Open(openCtx, full)
	if err != nil {
		a.Audit.Log(audit.Entry{
			Connection: c.Name, Kind: string(c.Kind), Action: "connect", OK: false, Error: err.Error(),
		})
		return nil, err
	}

	a.mu.Lock()
	if existing, ok := a.sessions[c.ID]; ok {
		a.mu.Unlock()
		_ = s.Close()
		return existing, nil
	}
	a.sessions[c.ID] = s
	a.mu.Unlock()

	a.Audit.Log(audit.Entry{
		Connection: c.Name, Kind: string(c.Kind), Action: "connect", OK: true,
	})
	return s, nil
}

// ValidateConnection 校验连接表单。
func ValidateConnection(c domain.ConnectionConfig) error {
	if c.Name == "" {
		return domain.NewError(domain.CodeValidation, "connection", "连接名称不能为空")
	}
	if !c.Kind.Valid() {
		return domain.NewError(domain.CodeValidation, "connection", "不支持的数据库类型 %q", c.Kind)
	}
	// 文件型数据库（SQLite）用 Host（或 params.file）保存文件路径：留空表示内存库，允许提交。
	if c.Host == "" && !c.Kind.IsFileBased() {
		return domain.NewError(domain.CodeValidation, "connection", "主机地址不能为空")
	}
	// 文件型数据库（SQLite）用 Host 保存文件路径，不需要端口。
	if !c.Kind.IsFileBased() && (c.Port < 1 || c.Port > 65535) {
		return domain.NewError(domain.CodeValidation, "connection", "端口必须在 1~65535 之间")
	}
	return nil
}

type nopSecrets struct{}

func (nopSecrets) Get(string) (string, error) { return "", credential.ErrNotFound }
func (nopSecrets) Put(string, string) error   { return nil }
func (nopSecrets) Delete(string) error        { return nil }
func (nopSecrets) Keys() ([]string, error)    { return nil, nil }
func (nopSecrets) Name() string               { return "none" }
