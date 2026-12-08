package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/xywendz/db-fly/internal/domain"
	"github.com/xywendz/db-fly/internal/platform/config"
	gh "github.com/xywendz/db-fly/internal/platform/github"
)

const (
	// oauthTokenKey 是 GitHub access token 在加密凭证库中的键。
	oauthTokenKey = "oauth/github/access_token"

	syncPollInterval = 30 * time.Second
	syncInitialDelay = 3 * time.Second
)

// SyncStatus 是前端展示所需的同步状态快照。
type SyncStatus struct {
	LoggedIn      bool      `json:"logged_in"`
	Login         string    `json:"login,omitempty"`
	State         string    `json:"state"` // disabled | login | idle | syncing | error
	LastSuccessAt time.Time `json:"last_success_at,omitzero"`
	LastError     string    `json:"last_error,omitempty"`
	GistID        string    `json:"gist_id,omitempty"`
}

// LoginSession 是设备码登录过程中展示给用户的公开信息。
type LoginSession struct {
	UserCode        string    `json:"user_code"`
	VerificationURI string    `json:"verification_uri"`
	ExpiresAt       time.Time `json:"expires_at,omitzero"`
	Status          string    `json:"status"` // pending | success | expired | denied | none
}

// SyncEvent 通过 sync:state 推送给前端，登录中时附带验证码信息。
type SyncEvent struct {
	SyncStatus
	LoginSession *LoginSession `json:"login_session,omitempty"`
}

// SyncAppliedEvent 在远端数据真正落地后推送，前端据此刷新连接树与收藏列表。
type SyncAppliedEvent struct {
	Applied bool `json:"applied"`
}

type loginState struct {
	deviceCode string
	userCode   string
	uri        string
	interval   time.Duration
	expiresAt  time.Time
	lastPoll   time.Time
	status     string
}

// SyncManager 编排设备码登录与后台同步。
//
// 同步在独立 goroutine 中静默运行；工作锁串行化定时器/手动/焦点触发；
// 本地变更检测靠内容哈希，不需要在每条业务写入路径埋点。
type SyncManager struct {
	a      *App
	oauth  *gh.OAuthClient
	gists  *gh.GistClient
	states *config.SyncStateStore

	mu      sync.Mutex
	state   config.SyncState
	login   *loginState
	syncing bool

	workMu  sync.Mutex
	trigger chan struct{}
	ctx     context.Context
	cancel  context.CancelFunc
}

func newSyncManager(a *App) *SyncManager {
	dir := ""
	if a.Config != nil {
		dir = filepath.Dir(a.Config.Path())
		if dir == "." {
			dir = ""
		}
	}
	states := config.NewSyncStateStore(dir)
	state, err := states.Load()
	if err != nil {
		log.Printf("读取同步状态失败，按新设备处理: %v", err)
		state = config.SyncState{}
	}
	return &SyncManager{
		a:       a,
		oauth:   &gh.OAuthClient{},
		gists:   &gh.GistClient{},
		states:  states,
		state:   state,
		trigger: make(chan struct{}, 1),
	}
}

// ---------- 对外状态与操作 ----------

func (a *App) StartSync(ctx context.Context) {
	if a.sync != nil {
		a.sync.Start(ctx)
	}
}

func (a *App) SyncStatus() SyncStatus {
	if a.sync == nil {
		return SyncStatus{State: "disabled"}
	}
	return a.sync.Status()
}

func (a *App) SyncLoginStart() (LoginSession, error) { return a.sync.LoginStart() }
func (a *App) SyncLoginPoll() (LoginSession, error)  { return a.sync.LoginPoll() }
func (a *App) SyncLoginCancel()                      { a.sync.LoginCancel() }
func (a *App) SyncLogout() error                     { return a.sync.Logout() }
func (a *App) SyncNow() error                        { return a.sync.SyncNow() }

func (a *App) SyncSetGistID(id string) error { return a.sync.SetGistID(id) }
func (a *App) SyncNotifyActive() {
	if a.sync != nil {
		a.sync.NotifyActive()
	}
}

func (m *SyncManager) Status() SyncStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.statusLocked()
}

func (m *SyncManager) statusLocked() SyncStatus {
	s := SyncStatus{
		LoggedIn:      strings.TrimSpace(m.state.Login) != "" || m.hasToken(),
		Login:         m.state.Login,
		State:         "idle",
		LastSuccessAt: m.state.LastSuccessAt,
		LastError:     m.state.LastError,
		GistID:        m.state.GistID,
	}
	switch {
	case m.login != nil:
		s.State = "login"
	case m.syncing:
		s.State = "syncing"
	case !s.LoggedIn:
		s.State = "disabled"
	case s.LastError != "":
		s.State = "error"
	}
	return s
}

func (m *SyncManager) hasToken() bool {
	token, err := m.a.Secrets.Get(oauthTokenKey)
	return err == nil && strings.TrimSpace(token) != ""
}

func (m *SyncManager) token() (string, error) {
	token, err := m.a.Secrets.Get(oauthTokenKey)
	if err != nil || strings.TrimSpace(token) == "" {
		return "", domain.NewError(domain.CodeAuthFailed, "sync", "尚未登录 GitHub")
	}
	return token, nil
}

func (m *SyncManager) emitLocked() {
	event := SyncEvent{SyncStatus: m.statusLocked()}
	if m.login != nil {
		event.LoginSession = &LoginSession{
			UserCode:        gh.FormatUserCode(m.login.userCode),
			VerificationURI: m.login.uri,
			ExpiresAt:       m.login.expiresAt,
			Status:          m.login.status,
		}
	}
	m.a.emit(EventSyncState, event)
}

func (m *SyncManager) saveStateLocked() {
	if err := m.states.Save(m.state); err != nil {
		log.Printf("保存同步状态失败: %v", err)
	}
}

// ---------- 设备码登录 ----------

func (m *SyncManager) LoginStart() (LoginSession, error) {
	if m.hasToken() {
		return LoginSession{}, domain.NewError(domain.CodeValidation, "sync", "已经登录 GitHub，请先退出登录")
	}
	m.mu.Lock()
	if m.login != nil {
		session := m.loginSessionLocked()
		m.mu.Unlock()
		return session, nil
	}
	m.mu.Unlock()

	auth, err := m.oauth.StartDeviceFlow(m.background())
	if err != nil {
		return LoginSession{}, domain.WrapError(domain.CodeAuthFailed, "sync", err, "启动 GitHub 授权失败")
	}
	m.mu.Lock()
	m.login = &loginState{
		deviceCode: auth.DeviceCode,
		userCode:   auth.UserCode,
		uri:        auth.VerificationURI,
		interval:   gh.PollInterval(auth.Interval),
		expiresAt:  gh.ParseExpiresIn(auth.ExpiresIn),
		status:     "pending",
	}
	session := m.loginSessionLocked()
	m.emitLocked()
	m.mu.Unlock()
	return session, nil
}

func (m *SyncManager) loginSessionLocked() LoginSession {
	if m.login == nil {
		return LoginSession{Status: "none"}
	}
	return LoginSession{
		UserCode:        gh.FormatUserCode(m.login.userCode),
		VerificationURI: m.login.uri,
		ExpiresAt:       m.login.expiresAt,
		Status:          m.login.status,
	}
}

func (m *SyncManager) LoginPoll() (LoginSession, error) {
	m.mu.Lock()
	if m.login == nil {
		m.mu.Unlock()
		return LoginSession{}, domain.NewError(domain.CodeNotFound, "sync", "没有进行中的 GitHub 授权")
	}
	if m.login.status != "pending" {
		session := m.loginSessionLocked()
		m.mu.Unlock()
		return session, nil
	}
	if time.Now().After(m.login.expiresAt) {
		m.login.status = "expired"
		session := m.loginSessionLocked()
		m.login = nil
		m.emitLocked()
		m.mu.Unlock()
		return session, nil
	}
	if !m.login.lastPoll.IsZero() && time.Now().Before(m.login.lastPoll.Add(m.login.interval)) {
		session := m.loginSessionLocked()
		m.mu.Unlock()
		return session, nil
	}
	m.login.lastPoll = time.Now()
	deviceCode := m.login.deviceCode
	m.mu.Unlock()

	token, err := m.oauth.Exchange(m.background(), deviceCode)
	switch {
	case err == nil:
		login, nameErr := m.oauth.Login(m.background(), token)
		if nameErr != nil {
			login = ""
		}
		if putErr := m.a.Secrets.Put(oauthTokenKey, token); putErr != nil {
			m.mu.Lock()
			m.state.LastError = "保存 GitHub token 失败: " + putErr.Error()
			m.saveStateLocked()
			m.emitLocked()
			m.mu.Unlock()
			return LoginSession{}, domain.WrapError(domain.CodePermission, "sync", putErr, "保存 GitHub token 失败")
		}
		m.mu.Lock()
		m.state.Login = login
		m.state.LastError = ""
		m.saveStateLocked()
		m.login = nil
		m.emitLocked()
		m.mu.Unlock()
		m.NotifyActive()
		return LoginSession{Status: "success"}, nil

	case errors.Is(err, gh.ErrAuthorizationPending):
		return m.LoginPollStatus(), nil
	case errors.Is(err, gh.ErrSlowDown):
		m.mu.Lock()
		if m.login != nil {
			m.login.interval += 5 * time.Second
		}
		m.mu.Unlock()
		return m.LoginPollStatus(), nil
	case errors.Is(err, gh.ErrExpiredToken), errors.Is(err, gh.ErrAccessDenied):
		status := "expired"
		if errors.Is(err, gh.ErrAccessDenied) {
			status = "denied"
		}
		m.mu.Lock()
		if m.login != nil {
			m.login.status = status
		}
		session := m.loginSessionLocked()
		m.login = nil
		m.emitLocked()
		m.mu.Unlock()
		return session, nil
	default:
		m.mu.Lock()
		if m.login != nil {
			m.state.LastError = err.Error()
			m.saveStateLocked()
			m.emitLocked()
		}
		m.mu.Unlock()
		return LoginSession{}, domain.WrapError(domain.CodeIO, "sync", err, "GitHub 授权请求失败")
	}
}

// LoginPollStatus 只读取当前会话状态，不触发网络请求。
func (m *SyncManager) LoginPollStatus() LoginSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.loginSessionLocked()
}

func (m *SyncManager) LoginCancel() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.login == nil {
		return
	}
	m.login = nil
	m.emitLocked()
}

func (m *SyncManager) Logout() error {
	if err := m.a.Secrets.Delete(oauthTokenKey); err != nil {
		return domain.WrapError(domain.CodePermission, "sync", err, "清除 GitHub token 失败")
	}
	m.mu.Lock()
	m.state.Login = ""
	m.state.GistID = ""
	m.state.LastETag = ""
	m.state.BaseHash = ""
	m.state.LastSuccessAt = time.Time{}
	m.state.LastError = ""
	m.state.FailedCount = 0
	m.saveStateLocked()
	m.login = nil
	m.emitLocked()
	m.mu.Unlock()
	_ = m.states.SaveBase(domain.EmptySyncPayload())
	return nil
}

func (m *SyncManager) SetGistID(id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return domain.NewError(domain.CodeValidation, "sync", "Gist ID 不能为空")
	}
	if _, err := m.token(); err != nil {
		return err
	}
	m.mu.Lock()
	m.state.GistID = id
	m.state.LastETag = ""
	m.state.BaseHash = ""
	m.state.LastError = ""
	m.saveStateLocked()
	m.emitLocked()
	m.mu.Unlock()
	m.NotifyActive()
	return nil
}

// ---------- 后台循环 ----------

func (m *SyncManager) background() context.Context {
	m.mu.Lock()
	ctx := m.ctx
	m.mu.Unlock()
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func (m *SyncManager) Start(ctx context.Context) {
	m.mu.Lock()
	if m.cancel != nil {
		m.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	m.ctx = ctx
	m.cancel = cancel
	m.mu.Unlock()

	go func() {
		timer := time.NewTimer(syncInitialDelay)
		defer timer.Stop()
		select {
		case <-timer.C:
			_ = m.tick(ctx)
		case <-ctx.Done():
			return
		}
		ticker := time.NewTicker(syncPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				_ = m.tick(ctx)
			case <-m.trigger:
				// 合并连续触发，避免窗口频繁切换导致重复请求。
				for {
					select {
					case <-m.trigger:
						continue
					default:
						_ = m.tick(ctx)
					}
					break
				}
			case <-ctx.Done():
				return
			}
		}
	}()
}

func (m *SyncManager) Stop() {
	m.mu.Lock()
	cancel := m.cancel
	m.cancel = nil
	m.ctx = nil
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (m *SyncManager) NotifyActive() {
	if !m.hasToken() {
		return
	}
	select {
	case m.trigger <- struct{}{}:
	default:
	}
}

func (m *SyncManager) SyncNow() error {
	if _, err := m.token(); err != nil {
		return err
	}
	return m.tick(m.background())
}

func (m *SyncManager) tick(ctx context.Context) error {
	if !m.workMu.TryLock() {
		return nil
	}
	defer m.workMu.Unlock()

	token, err := m.token()
	if err != nil {
		return err
	}

	m.mu.Lock()
	m.syncing = true
	m.emitLocked()
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.syncing = false
		m.emitLocked()
		m.mu.Unlock()
	}()

	local, err := m.snapshot()
	if err != nil {
		return m.fail(err)
	}
	localHash := dataHash(local)

	m.mu.Lock()
	gistID := m.state.GistID
	m.mu.Unlock()
	if gistID == "" {
		discovered, err := m.gists.Discover(ctx, token)
		if err != nil {
			return m.fail(err)
		}
		if discovered == "" {
			created, err := m.gists.Create(ctx, token, encodePayload(local))
			if err != nil {
				return m.fail(err)
			}
			discovered = created.ID
		}
		gistID = discovered
		m.mu.Lock()
		m.state.GistID = gistID
		m.saveStateLocked()
		m.mu.Unlock()
	}

	remoteGist, err := m.gists.Get(ctx, token, gistID)
	if err != nil {
		return m.fail(err)
	}
	remote, err := decodePayload(remoteGist.Content)
	if err != nil {
		return m.fail(err)
	}

	m.mu.Lock()
	lastETag, baseHash := m.state.LastETag, m.state.BaseHash
	m.mu.Unlock()
	localChanged := baseHash == "" || localHash != baseHash
	remoteChanged := remoteGist.ETag == "" || remoteGist.ETag != lastETag
	if !localChanged && !remoteChanged {
		return nil
	}

	base, err := m.states.LoadBase()
	if err != nil {
		return m.fail(err)
	}
	base = domain.SanitizeForSync(base)

	merged := domain.MergeSync(base, local, remote, time.Now())
	if err := m.apply(merged, remoteChanged); err != nil {
		return m.fail(err)
	}
	merged.DeviceID = m.deviceID()
	merged.UpdatedAt = time.Now()

	pushed, err := m.gists.Update(ctx, token, gistID, remoteGist.ETag, encodePayload(merged))
	if errors.Is(err, gh.ErrGistConflict) {
		// 另一台设备刚写过：重读 → 重新合并 → 再校验更新，最多一次。
		latest, getErr := m.gists.Get(ctx, token, gistID)
		if getErr != nil {
			return m.fail(getErr)
		}
		remote2, decodeErr := decodePayload(latest.Content)
		if decodeErr != nil {
			return m.fail(decodeErr)
		}
		local2, snapErr := m.snapshot()
		if snapErr != nil {
			return m.fail(snapErr)
		}
		merged = domain.MergeSync(base, local2, remote2, time.Now())
		if err := m.apply(merged, true); err != nil {
			return m.fail(err)
		}
		merged.DeviceID = m.deviceID()
		merged.UpdatedAt = time.Now()
		pushed, err = m.gists.Update(ctx, token, gistID, latest.ETag, encodePayload(merged))
	}
	if err != nil {
		return m.fail(err)
	}

	// 应用后本地文件可能已被重新计算，用最终快照算哈希避免反复同步。
	finalSnapshot, err := m.snapshot()
	if err != nil {
		return m.fail(err)
	}
	m.mu.Lock()
	m.state.LastSuccessAt = time.Now()
	m.state.LastETag = pushed.ETag
	m.state.BaseHash = dataHash(finalSnapshot)
	m.state.FailedCount = 0
	m.state.LastError = ""
	m.saveStateLocked()
	m.emitLocked()
	m.mu.Unlock()
	if err := m.states.SaveBase(domain.SanitizeForSync(merged)); err != nil {
		log.Printf("保存同步基准失败: %v", err)
	}
	return nil
}

func (m *SyncManager) fail(err error) error {
	m.mu.Lock()
	m.state.FailedCount++
	m.state.LastError = err.Error()
	m.saveStateLocked()
	m.emitLocked()
	m.mu.Unlock()
	return err
}

func (m *SyncManager) deviceID() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state.DeviceID
}

// ---------- 快照读取与落地 ----------

func (m *SyncManager) snapshot() (domain.SyncPayload, error) {
	cfg, err := m.a.loadConfig()
	if err != nil {
		return domain.SyncPayload{}, err
	}
	p := domain.EmptySyncPayload()
	p.DeviceID = m.deviceID()
	p.UpdatedAt = time.Now()
	p.Connections = append([]domain.ConnectionConfig{}, cfg.Connections...)
	p.ConnectionGroups = config.CollectConnectionGroups(cfg)
	p.SavedFolders = config.CollectSavedFolders(cfg)
	for _, q := range cfg.SavedQueries {
		p.SavedQueries = append(p.SavedQueries, domain.SyncSavedQuery{
			ID: q.ID, Name: q.Name, Folder: q.Folder, Kind: q.Kind,
			Connection: q.Connection, Database: q.Database,
			Collection: q.Collection, Language: q.Language,
			Text: q.Text, UpdatedAt: q.UpdatedAt,
		})
	}
	p.Tombstones = append([]domain.SyncTombstone{}, cfg.SyncTombstones...)
	return domain.SanitizeForSync(p), nil
}

func (m *SyncManager) apply(p domain.SyncPayload, notify bool) error {
	queries := make([]config.SavedQuery, 0, len(p.SavedQueries))
	for _, q := range p.SavedQueries {
		queries = append(queries, config.SavedQuery{
			ID: q.ID, Name: q.Name, Folder: q.Folder, Kind: q.Kind,
			Connection: q.Connection, Database: q.Database,
			Collection: q.Collection, Language: q.Language,
			Text: q.Text, UpdatedAt: q.UpdatedAt,
		})
	}
	current, err := m.a.loadConfig()
	if err != nil {
		return err
	}
	keptIDs := map[string]bool{}
	for _, c := range p.Connections {
		keptIDs[c.ID] = true
	}
	err = m.a.mutateConfig(func(cfg *config.Config) error {
		// 偏好设置、查询历史与连接密码是本机数据，不参与同步。
		cfg.Connections = append([]domain.ConnectionConfig{}, p.Connections...)
		cfg.ConnectionGroups = append([]string{}, p.ConnectionGroups...)
		cfg.SavedFolders = append([]string{}, p.SavedFolders...)
		cfg.SavedQueries = queries
		cfg.SyncTombstones = append([]domain.SyncTombstone{}, p.Tombstones...)
		config.PruneSyncTombstones(cfg, time.Now())
		return nil
	})
	if err != nil {
		return err
	}
	for _, c := range current.Connections {
		if !keptIDs[c.ID] {
			m.a.DropSession(c.ID)
		}
	}
	if notify {
		m.a.emit(EventSyncApplied, SyncAppliedEvent{Applied: true})
	}
	return nil
}

// dataHash 忽略时间戳与设备 ID，只对真正的数据内容取哈希。
func dataHash(p domain.SyncPayload) string {
	q := p
	q.DeviceID = ""
	q.UpdatedAt = time.Time{}
	b, err := json.Marshal(q)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func encodePayload(p domain.SyncPayload) string {
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return "{}"
	}
	return string(b)
}

func decodePayload(content string) (domain.SyncPayload, error) {
	if strings.TrimSpace(content) == "" {
		return domain.EmptySyncPayload(), nil
	}
	var p domain.SyncPayload
	if err := json.Unmarshal([]byte(content), &p); err != nil {
		return domain.SyncPayload{}, fmt.Errorf("远端同步数据格式错误: %w", err)
	}
	if p.Schema != domain.SyncSchemaVersion {
		return domain.SyncPayload{}, fmt.Errorf("远端同步数据版本 %d 不受支持（当前版本 %d）", p.Schema, domain.SyncSchemaVersion)
	}
	return domain.SanitizeForSync(p), nil
}
