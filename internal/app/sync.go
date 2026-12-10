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
	"github.com/xywendz/db-fly/internal/platform/credential"
	gh "github.com/xywendz/db-fly/internal/platform/github"
)

const (
	// oauthTokenKey 是 GitHub access token 在加密凭证库中的键。
	oauthTokenKey = "oauth/github/access_token"
	// refresh token 与到期时间同样只存本机凭证库，绝不进入同步载荷。
	oauthRefreshTokenKey = "oauth/github/refresh_token"
	oauthExpiresAtKey    = "oauth/github/expires_at"
	// tokenRefreshAhead 是到期前主动轮换 access token 的提前量。
	tokenRefreshAhead = 2 * time.Minute
)

// syncInitialDelay 是启动后首次检查同步的延迟：等前端订阅完 sync:state 事件再发请求，
// 否则最早那几条状态推送会丢失，界面停在「未同步」上。测试可临时改小。
var syncInitialDelay = 3 * time.Second

// SyncStatus 是前端展示所需的同步状态快照。
type SyncStatus struct {
	LoggedIn      bool      `json:"logged_in"`
	Login         string    `json:"login,omitempty"`
	State         string    `json:"state"` // disabled | login | idle | syncing | error
	LastSuccessAt time.Time `json:"last_success_at,omitzero"`
	LastError     string    `json:"last_error,omitempty"`
	GistID        string    `json:"gist_id,omitempty"`
	// PasswordEnabled 只暴露是否设置，绝不回传密码明文。
	PasswordEnabled bool `json:"password_enabled"`
	// SyncPasswords 表示是否把加密后的连接密码一并同步。
	SyncPasswords bool `json:"sync_passwords"`
	// RateLimitedUntil 是 GitHub API 限流的恢复时间；未限流时为零值。
	RateLimitedUntil time.Time `json:"rate_limited_until,omitzero"`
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
// 同步只在两种时机发生：软件启动时向服务端检查一次，以及本地同步数据（连接、
// 分组、收藏、墓碑）真的发生改动时。不设定时轮询——远端改动由下次启动或下次本地
// 改动时的合并流程带回，需要立刻拉取时用设置页的「立即同步」。
// 本地变更检测靠内容指纹 + 内容哈希，不需要在每条业务写入路径埋点。
type SyncManager struct {
	a      *App
	oauth  *gh.OAuthClient
	gists  *gh.GistClient
	states *config.SyncStateStore

	mu      sync.Mutex
	state   config.SyncState
	login   *loginState
	syncing bool
	// applying 表示当前正处于「把远端数据落盘」的过程：此时的配置写入由同步自己触发，
	// 不能再反过来触发一轮同步。
	applying bool
	// localFingerprint 是上次观察到的同步相关本地数据指纹，用于区分
	// 「改了连接/收藏」与「只是改了主题、字号」这类本机偏好。
	localFingerprint string
	// 更换密码期间，用旧密码读取远端、新密码写回；同步成功后清空。
	pendingReadPassword string
	passwordRotating    bool

	workMu sync.Mutex
	// tokenMu 串行化 refresh token 轮换：刷新一次后旧 refresh token 立即失效。
	tokenMu sync.Mutex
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
	m := &SyncManager{
		a:       a,
		oauth:   &gh.OAuthClient{},
		states:  states,
		state:   state,
		trigger: make(chan struct{}, 1),
	}
	m.gists = &gh.GistClient{RefreshToken: func(ctx context.Context) (string, error) {
		return m.refreshAccessToken(ctx)
	}}
	return m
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

func (a *App) SyncSetGistID(id string) error          { return a.sync.SetGistID(id) }
func (a *App) SyncSetPassword(password string) error  { return a.sync.SetPassword(password) }
func (a *App) SyncSetPasswordSync(enabled bool) error { return a.sync.SetPasswordSync(enabled) }
func (a *App) SyncPassword() (string, error)          { return a.sync.SyncPassword() }

// SyncNotifyActive 供外部（HTTP RPC / 前端）声明「本地同步数据已修改」。
// 打开软件时的检查由 SyncManager.Start 负责，不依赖前端调用。
func (a *App) SyncNotifyActive() {
	if a.sync != nil {
		a.sync.NotifyLocalChange()
	}
}

func (m *SyncManager) Status() SyncStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.statusLocked()
}

func (m *SyncManager) statusLocked() SyncStatus {
	s := SyncStatus{
		LoggedIn:         strings.TrimSpace(m.state.Login) != "" || m.hasToken(),
		Login:            m.state.Login,
		State:            "idle",
		LastSuccessAt:    m.state.LastSuccessAt,
		LastError:        m.state.LastError,
		GistID:           m.state.GistID,
		PasswordEnabled:  m.hasPassword(),
		SyncPasswords:    m.state.SyncPasswords,
		RateLimitedUntil: m.activeRateLimitLocked(),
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

// activeRateLimitLocked 返回仍在生效的限流恢复时间；窗口已过则返回零值。
func (m *SyncManager) activeRateLimitLocked() time.Time {
	if m.state.RateLimitedUntil.IsZero() || time.Now().After(m.state.RateLimitedUntil) {
		return time.Time{}
	}
	return m.state.RateLimitedUntil
}

func (m *SyncManager) rateLimitedUntil() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.activeRateLimitLocked()
}

func (m *SyncManager) hasPassword() bool {
	password, err := m.a.Secrets.Get(syncPasswordKey)
	return err == nil && password != ""
}

// SyncPassword 返回本机保存的同步口令明文，供设置页确认或查看。
func (m *SyncManager) SyncPassword() (string, error) {
	return m.password()
}

func (m *SyncManager) password() (string, error) {
	password, err := m.a.Secrets.Get(syncPasswordKey)
	if errors.Is(err, credential.ErrNotFound) {
		return "", nil // 从未设置过密码
	}
	if err != nil {
		return "", domain.WrapError(domain.CodePermission, "sync", err, "读取同步密码失败")
	}
	return password, nil
}

func (m *SyncManager) token() (string, error) {
	token, err := m.a.Secrets.Get(oauthTokenKey)
	if err != nil || strings.TrimSpace(token) == "" {
		// 设备码授权进行中也会走到这里（后台空转），绝不能清理 m.login 或改写 LastError。
		return "", domain.NewError(domain.CodeAuthFailed, "sync", "尚未登录 GitHub")
	}
	if at := m.tokenExpiresAt(); !at.IsZero() && time.Until(at) <= tokenRefreshAhead {
		return m.refreshAccessToken(m.background())
	}
	return token, nil
}

func (m *SyncManager) tokenExpiresAt() time.Time {
	raw, err := m.a.Secrets.Get(oauthExpiresAtKey)
	if errors.Is(err, credential.ErrNotFound) || err != nil || strings.TrimSpace(raw) == "" {
		return time.Time{}
	}
	at, err := time.Parse(time.RFC3339, strings.TrimSpace(raw))
	if err != nil {
		return time.Time{}
	}
	return at
}

// storeToken 把一次 token 响应的全部凭据写入本机加密凭证库。
// 刷新响应未附带新的 refresh token 时保留旧值，避免提前失去授权。
func (m *SyncManager) storeToken(tok gh.Token) error {
	if strings.TrimSpace(tok.AccessToken) == "" {
		return domain.NewError(domain.CodeAuthFailed, "sync", "GitHub 未返回 access token")
	}
	if err := m.a.Secrets.Put(oauthTokenKey, tok.AccessToken); err != nil {
		return domain.WrapError(domain.CodePermission, "sync", err, "保存 GitHub token 失败")
	}
	if tok.RefreshToken != "" {
		if err := m.a.Secrets.Put(oauthRefreshTokenKey, tok.RefreshToken); err != nil {
			return domain.WrapError(domain.CodePermission, "sync", err, "保存 GitHub refresh token 失败")
		}
	}
	if tok.ExpiresAt.IsZero() {
		if err := m.a.Secrets.Delete(oauthExpiresAtKey); err != nil {
			log.Printf("清除 token 到期时间失败: %v", err)
		}
		return nil
	}
	if err := m.a.Secrets.Put(oauthExpiresAtKey, tok.ExpiresAt.UTC().Format(time.RFC3339)); err != nil {
		return domain.WrapError(domain.CodePermission, "sync", err, "保存 token 到期时间失败")
	}
	return nil
}

// refreshAccessToken 轮换 token；refresh token 失效或不存在时清理本机授权。
func (m *SyncManager) refreshAccessToken(ctx context.Context) (string, error) {
	m.tokenMu.Lock()
	defer m.tokenMu.Unlock()
	refresh, err := m.a.Secrets.Get(oauthRefreshTokenKey)
	if errors.Is(err, credential.ErrNotFound) || err != nil || strings.TrimSpace(refresh) == "" {
		return "", m.expireAuth("GitHub 授权已过期，请重新登录")
	}
	tok, err := m.oauth.Refresh(ctx, refresh)
	if errors.Is(err, gh.ErrBadRefreshToken) {
		return "", m.expireAuth("GitHub 授权已过期，请重新登录")
	}
	if err != nil {
		return "", domain.WrapError(domain.CodeAuthFailed, "sync", err, "刷新 GitHub 授权失败")
	}
	if err := m.storeToken(tok); err != nil {
		return "", err
	}
	return tok.AccessToken, nil
}

// expireAuth 清理本机授权状态，并把可操作的过期原因展示在同步状态中。
func (m *SyncManager) expireAuth(reason string) error {
	_ = m.a.Secrets.Delete(oauthTokenKey)
	_ = m.a.Secrets.Delete(oauthRefreshTokenKey)
	_ = m.a.Secrets.Delete(oauthExpiresAtKey)
	m.mu.Lock()
	m.state.Login = ""
	m.state.GistID = ""
	m.state.LastETag = ""
	m.state.BaseHash = ""
	m.state.LastSuccessAt = time.Time{}
	m.state.LastError = reason
	m.state.FailedCount = 0
	m.state.RateLimitedUntil = time.Time{}
	m.login = nil
	m.saveStateLocked()
	m.emitLocked()
	m.mu.Unlock()
	_ = m.states.SaveBase(domain.EmptySyncPayload())
	return domain.NewError(domain.CodeAuthFailed, "sync", "%s", reason)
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

	tok, err := m.oauth.ExchangeToken(m.background(), deviceCode)
	switch {
	case err == nil:
		login, nameErr := m.oauth.Login(m.background(), tok.AccessToken)
		if nameErr != nil {
			login = ""
		}
		if putErr := m.storeToken(tok); putErr != nil {
			m.mu.Lock()
			m.state.LastError = putErr.Error()
			m.saveStateLocked()
			m.emitLocked()
			m.mu.Unlock()
			return LoginSession{}, putErr
		}
		m.mu.Lock()
		m.state.Login = login
		m.state.LastError = ""
		m.saveStateLocked()
		m.login = nil
		m.emitLocked()
		m.mu.Unlock()
		m.NotifyLocalChange()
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
	if err := m.a.Secrets.Delete(oauthRefreshTokenKey); err != nil {
		return domain.WrapError(domain.CodePermission, "sync", err, "清除 GitHub refresh token 失败")
	}
	if err := m.a.Secrets.Delete(oauthExpiresAtKey); err != nil {
		return domain.WrapError(domain.CodePermission, "sync", err, "清除 token 到期时间失败")
	}
	if err := m.a.Secrets.Delete(syncPasswordKey); err != nil {
		log.Printf("清除同步密码失败: %v", err)
	}
	m.mu.Lock()
	m.state.Login = ""
	m.state.GistID = ""
	m.state.LastETag = ""
	m.state.BaseHash = ""
	m.state.LastSuccessAt = time.Time{}
	m.state.LastError = ""
	m.state.FailedCount = 0
	m.state.RateLimitedUntil = time.Time{}
	m.state.SyncPasswords = false
	m.pendingReadPassword = ""
	m.passwordRotating = false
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
	m.NotifyLocalChange()
	return nil
}

// SetPassword 设置/清除同步口令。口令只写入本机加密凭证库，不进入同步载荷。
// 口令内容不设任何限制；变更时保留旧值用于读取旧版整体加密的远端。
func (m *SyncManager) SetPassword(password string) error {
	// 与正在进行的同步串行化，避免同步完成后清空刚刚设置的轮换状态。
	m.workMu.Lock()
	notify := false
	defer func() {
		m.workMu.Unlock()
		if notify {
			m.NotifyLocalChange() // 触发必须在释放工作锁之后，否则会被后台 goroutine 立即跳过
		}
	}()
	old, err := m.password()
	if err != nil {
		return err
	}
	if old == password {
		return nil
	}
	if err := m.a.Secrets.Put(syncPasswordKey, password); err != nil {
		return domain.WrapError(domain.CodePermission, "sync", err, "保存同步密码失败")
	}
	m.mu.Lock()
	m.pendingReadPassword = old
	m.passwordRotating = true
	m.state.BaseHash = "" // 内容未变也要重写远端，让 Gist 切换到新密码
	m.state.LastError = ""
	m.saveStateLocked()
	m.emitLocked()
	m.mu.Unlock()
	notify = true
	return nil
}

// SetPasswordSync 控制是否把加密后的连接密码写入同步载荷。
func (m *SyncManager) SetPasswordSync(enabled bool) error {
	m.mu.Lock()
	if m.state.SyncPasswords == enabled {
		m.mu.Unlock()
		return nil
	}
	m.state.SyncPasswords = enabled
	m.state.BaseHash = "" // 载荷结构发生变化，强制重写远端
	m.state.LastError = ""
	m.saveStateLocked()
	m.emitLocked()
	m.mu.Unlock()
	m.NotifyLocalChange()
	return nil
}

// decodeRemotePayload 读取远端载荷：新版是明文 JSON（仅密码字段为密文）；
// 旧版整体加密的 Gist 仍兼容，轮换时两种口令都尝试一次。
func (m *SyncManager) decodeRemotePayload(content, readPassword, writePassword string) (domain.SyncPayload, error) {
	if !strings.HasPrefix(content, syncEnvelopePrefix) {
		return decodePayload(content)
	}
	plain, err := openSyncContent(content, readPassword)
	if errors.Is(err, errSyncPasswordInvalid) && readPassword != writePassword {
		plain, err = openSyncContent(content, writePassword)
	}
	if errors.Is(err, errSyncPasswordRequired) || errors.Is(err, errSyncPasswordInvalid) {
		return domain.SyncPayload{}, domain.WrapError(domain.CodeValidation, "sync", err, "%s", err.Error())
	}
	if err != nil {
		return domain.SyncPayload{}, err
	}
	return decodePayload(plain)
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

	// 记下启动时的本地数据指纹：此后只有真正改动同步数据才会触发同步，
	// 改主题、改字号这类本机偏好不会白跑一次网络请求。
	m.rememberFingerprint()

	go func() {
		// 打开软件时向服务端检查一次：远端有变化就合并回本地并写回。
		timer := time.NewTimer(syncInitialDelay)
		select {
		case <-timer.C:
			_ = m.run(ctx)
		case <-ctx.Done():
			timer.Stop()
			return
		}
		timer.Stop()

		// 之后只等本地改动触发；没有轮询，也就不会在空闲时消耗 GitHub 配额。
		for {
			select {
			case <-m.trigger:
				// 合并连续触发：一次改动可能伴随多次配置保存。
				for {
					select {
					case <-m.trigger:
						continue
					default:
					}
					break
				}
				_ = m.run(ctx)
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

// NotifyLocalChange 由同步数据相关的设置变更调用（登录完成、指定 Gist、改同步口令等），
// 立即排一次同步。配置文件的改动请走 NotifyConfigSaved，那里会先比对指纹。
func (m *SyncManager) NotifyLocalChange() {
	if !m.hasToken() {
		return
	}
	m.requestSync()
}

// NotifyConfigSaved 在每次配置落盘后调用，判断这次保存是否动了同步数据。
// 只有连接、分组、收藏、墓碑真正变化时才触发同步；偏好设置属于本机数据，直接忽略。
func (m *SyncManager) NotifyConfigSaved(cfg *config.Config) {
	if !m.hasToken() {
		return
	}
	fingerprint := syncFingerprint(cfg)
	m.mu.Lock()
	prev, applying := m.localFingerprint, m.applying
	m.localFingerprint = fingerprint
	m.mu.Unlock()
	// applying：这批写入来自远端合并本身，触发同步只会绕回自己；
	// prev == fingerprint：这次保存只改了本机偏好，同步数据没变。
	if applying || prev == fingerprint {
		return
	}
	m.requestSync()
}

// requestSync 把一次同步请求投递给后台 goroutine；已有待处理请求时直接合并。
func (m *SyncManager) requestSync() {
	select {
	case m.trigger <- struct{}{}:
	default:
	}
}

// rememberFingerprint 记录当前配置里的同步数据指纹，作为后续变更判断的基准。
func (m *SyncManager) rememberFingerprint() {
	cfg, err := m.a.loadConfig()
	if err != nil {
		return
	}
	fingerprint := syncFingerprint(cfg)
	m.mu.Lock()
	m.localFingerprint = fingerprint
	m.mu.Unlock()
}

// syncFingerprint 只对参与同步的数据取指纹：连接、分组、收藏、墓碑。
// 偏好设置与查询历史是本机数据，不进入同步载荷，也不应触发同步。
func syncFingerprint(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	queries := make([]domain.SyncSavedQuery, 0, len(cfg.SavedQueries))
	for _, q := range cfg.SavedQueries {
		queries = append(queries, domain.SyncSavedQuery{
			ID: q.ID, Name: q.Name, Folder: q.Folder, Kind: q.Kind,
			Connection: q.Connection, Database: q.Database,
			Collection: q.Collection, Language: q.Language,
			Text: q.Text, UpdatedAt: q.UpdatedAt,
		})
	}
	return dataHash(domain.SanitizeForSync(domain.SyncPayload{
		Connections:      cfg.Connections,
		ConnectionGroups: config.CollectConnectionGroups(cfg),
		SavedFolders:     config.CollectSavedFolders(cfg),
		SavedQueries:     queries,
		Tombstones:       cfg.SyncTombstones,
	}))
}

// SyncNow 立即同步一次；调用方是用户手动点击，因此等当前同步结束后再跑，不会被丢弃。
func (m *SyncManager) SyncNow() error {
	if _, err := m.token(); err != nil {
		return err
	}
	return m.run(m.background())
}

// tick 用于内部的可丢弃触发：已有同步在跑时直接放弃本次，避免重复请求。
func (m *SyncManager) tick(ctx context.Context) error {
	if !m.workMu.TryLock() {
		return nil
	}
	defer m.workMu.Unlock()
	return m.doSync(ctx)
}

// run 串行执行一次同步并等待工作锁：启动检查与本地改动触发都用它，
// 保证「刚改完就退出」这类改动不会被 TryLock 丢掉。
func (m *SyncManager) run(ctx context.Context) error {
	m.workMu.Lock()
	defer m.workMu.Unlock()
	return m.doSync(ctx)
}

func (m *SyncManager) doSync(ctx context.Context) error {
	// 限流窗口内不发起任何请求：GitHub 的主配额按小时窗口恢复，
	// 提前重试只会继续收到 403，并把「最近错误」刷成同一条消息。
	if until := m.rateLimitedUntil(); !until.IsZero() {
		return domain.NewError(domain.CodeRateLimited, "sync",
			"GitHub API 速率限制，%s 后自动恢复", until.Local().Format("01-02 15:04"))
	}

	token, err := m.token()
	if err != nil {
		return err
	}
	password, err := m.password()
	if err != nil {
		return m.fail(err)
	}
	m.mu.Lock()
	readPassword := password
	if m.passwordRotating && m.pendingReadPassword != "" {
		readPassword = m.pendingReadPassword
	}
	m.mu.Unlock()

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
	gistID, lastETag, baseHash := m.state.GistID, m.state.LastETag, m.state.BaseHash
	m.mu.Unlock()
	localChanged := baseHash == "" || localHash != baseHash

	if gistID == "" {
		token, err = m.token() // 每个网络操作前重取，避免带上已轮换的旧 token
		if err != nil {
			return m.fail(err)
		}
		discovered, err := m.gists.Discover(ctx, token)
		if err != nil {
			return m.fail(err)
		}
		if discovered == "" {
			token, err = m.token()
			if err != nil {
				return m.fail(err)
			}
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

	token, err = m.token()
	if err != nil {
		return m.fail(err)
	}
	// 本地无改动时走条件请求：远端没变就是一个 304，GitHub 不计入速率限制，
	// 所以「启动时检查一次」在谁都没改的情况下几乎不消耗配额。
	var remoteGist gh.Gist
	if !localChanged && lastETag != "" {
		remoteGist, err = m.gists.GetIfChanged(ctx, token, gistID, lastETag)
		if err != nil {
			return m.fail(err)
		}
		if remoteGist.NotModified {
			return nil
		}
	} else {
		remoteGist, err = m.gists.Get(ctx, token, gistID)
		if err != nil {
			return m.fail(err)
		}
	}
	remote, err := m.decodeRemotePayload(remoteGist.Content, readPassword, password)
	if err != nil {
		return m.fail(err)
	}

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
	if !m.passwordSyncEnabled() {
		merged.Passwords = map[string]string{}
	}
	if err := m.apply(merged, remoteChanged); err != nil {
		return m.fail(err)
	}
	merged.DeviceID = m.deviceID()
	merged.UpdatedAt = time.Now()

	token, err = m.token()
	if err != nil {
		return m.fail(err)
	}
	pushed, err := m.gists.Update(ctx, token, gistID, remoteGist.ETag, encodePayload(merged))
	if errors.Is(err, gh.ErrGistConflict) {
		// 另一台设备刚写过：重读 → 重新合并 → 再校验更新，最多一次。
		token, err = m.token()
		if err != nil {
			return m.fail(err)
		}
		latest, getErr := m.gists.Get(ctx, token, gistID)
		if getErr != nil {
			return m.fail(getErr)
		}
		remote2, decodeErr := m.decodeRemotePayload(latest.Content, readPassword, password)
		if decodeErr != nil {
			return m.fail(decodeErr)
		}
		local2, snapErr := m.snapshot()
		if snapErr != nil {
			return m.fail(snapErr)
		}
		merged = domain.MergeSync(base, local2, remote2, time.Now())
		if !m.passwordSyncEnabled() {
			merged.Passwords = map[string]string{}
		}
		if err := m.apply(merged, true); err != nil {
			return m.fail(err)
		}
		merged.DeviceID = m.deviceID()
		merged.UpdatedAt = time.Now()
		token, err = m.token()
		if err != nil {
			return m.fail(err)
		}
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
	m.state.RateLimitedUntil = time.Time{}
	m.pendingReadPassword = ""
	m.passwordRotating = false
	m.saveStateLocked()
	m.emitLocked()
	m.mu.Unlock()
	if err := m.states.SaveBase(domain.SanitizeForSync(merged)); err != nil {
		log.Printf("保存同步基准失败: %v", err)
	}
	return nil
}

func (m *SyncManager) fail(err error) error {
	// 限流不是故障：记录恢复时间，窗口内不再发请求，也不累加失败次数，
	// 避免「最近错误」被同一条 403 反复刷新，掩盖真正的问题。
	var limited *gh.RateLimitError
	if errors.As(err, &limited) {
		until := limited.RetryAt()
		m.mu.Lock()
		m.state.RateLimitedUntil = until
		m.state.FailedCount = 0
		m.state.LastError = limited.Error()
		m.saveStateLocked()
		m.emitLocked()
		m.mu.Unlock()
		return domain.NewError(domain.CodeRateLimited, "sync", "%s", limited.Error())
	}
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

func (m *SyncManager) passwordSyncEnabled() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state.SyncPasswords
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
	clean := domain.SanitizeForSync(p)

	// 只有开启同步开关时才把连接密码加密后写入载荷；连接与收藏始终是明文。
	m.mu.Lock()
	syncPasswords := m.state.SyncPasswords
	m.mu.Unlock()
	if syncPasswords {
		password, err := m.password()
		if err != nil {
			return domain.SyncPayload{}, err
		}
		if password != "" {
			for _, c := range clean.Connections {
				plain, err := m.a.Secrets.Get(c.SecretKey())
				if err != nil || plain == "" {
					continue
				}
				sealed, err := sealSyncContent(plain, password)
				if err != nil {
					return domain.SyncPayload{}, err
				}
				clean.Passwords[c.ID] = sealed
			}
		}
	}
	return clean, nil
}

func (m *SyncManager) apply(p domain.SyncPayload, notify bool) error {
	// 落盘期间的配置写入由同步自己发起，不能再反过来触发新一轮同步。
	m.mu.Lock()
	m.applying = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.applying = false
		m.mu.Unlock()
	}()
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
		// 偏好设置与查询历史是本机数据，不参与同步；密码按开关单独加密同步。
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
	// 远端的密码密文解密后写回本机凭证库；单个密文损坏不影响其他数据。
	m.mu.Lock()
	syncPasswords := m.state.SyncPasswords
	m.mu.Unlock()
	if syncPasswords && len(p.Passwords) > 0 {
		password, err := m.password()
		if err != nil {
			return err
		}
		if password != "" {
			for _, c := range p.Connections {
				sealed := p.Passwords[c.ID]
				if sealed == "" {
					continue
				}
				plain, err := openSyncContent(sealed, password)
				if err != nil {
					continue
				}
				if err := m.a.Secrets.Put(c.SecretKey(), plain); err != nil {
					return err
				}
			}
		}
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
