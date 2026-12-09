package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xywendz/db-fly/internal/domain"
	"github.com/xywendz/db-fly/internal/platform/config"
	"github.com/xywendz/db-fly/internal/platform/credential"
	gh "github.com/xywendz/db-fly/internal/platform/github"
)

type syncTestEmitter struct{}

func (syncTestEmitter) Emit(string, ...any) {}

func newSyncTestApp(t *testing.T, dir string) *App {
	t.Helper()
	store, err := config.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	secrets, err := credential.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	core := New(store, secrets, nil)
	core.SetEmitter(syncTestEmitter{})
	if err := core.Secrets.Put(oauthTokenKey, "tok"); err != nil {
		t.Fatal(err)
	}
	return core
}

func newGistServer(t *testing.T) (*httptest.Server, func() string) {
	t.Helper()
	var mu sync.Mutex
	content := ""
	etag := `"v0"`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Header.Get("Authorization") != "Bearer tok":
			w.WriteHeader(http.StatusUnauthorized)
		case r.Method == http.MethodGet && r.URL.RawQuery == "per_page=100":
			_, _ = io.WriteString(w, `[]`)
		case r.Method == http.MethodGet:
			w.Header().Set("ETag", etag)
			doc := map[string]any{
				"id": "g1",
				"files": map[string]any{
					gh.SyncFileName: map[string]string{"content": content},
				},
			}
			_ = json.NewEncoder(w).Encode(doc)
		case r.Method == http.MethodPatch:
			for _, header := range []string{"If-Match", "If-None-Match", "If-Modified-Since", "If-Unmodified-Since", "If-Range"} {
				if value := r.Header.Get(header); value != "" {
					t.Errorf("PATCH 不应携带条件头 %s: %s", header, value)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
			}
			var body struct {
				Files map[string]struct {
					Content string `json:"content"`
				} `json:"files"`
			}
			b, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(b, &body); err != nil {
				t.Errorf("解析 PATCH 失败: %v", err)
			}
			content = body.Files[gh.SyncFileName].Content
			etag = `"v` + etag[2:len(etag)-1] + `x"`
			w.Header().Set("ETag", etag)
			_, _ = io.WriteString(w, `{"id":"g1"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() string {
		mu.Lock()
		defer mu.Unlock()
		return content
	}
}

func saveSyncConnection(t *testing.T, core *App, name, host string) {
	t.Helper()
	cfg, err := core.Config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Connections = append(cfg.Connections, domain.ConnectionConfig{
		ID: NewID(), Name: name, Kind: domain.KindMySQL, Host: host,
		Port: 3306, UpdatedAt: time.Now(),
	})
	cfg.ConnectionGroups = append(cfg.ConnectionGroups, "dev")
	cfg.SavedQueries = append(cfg.SavedQueries, config.SavedQuery{
		ID: NewID(), Name: name + "-query", Text: "select 1", UpdatedAt: time.Now(),
	})
	if err := core.Config.Save(cfg); err != nil {
		t.Fatal(err)
	}
}

func setSyncConnectionPassword(t *testing.T, core *App, name, password string) {
	t.Helper()
	cfg, err := core.Config.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cfg.Connections {
		if c.Name == name {
			if err := core.Secrets.Put(c.SecretKey(), password); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatalf("未找到连接 %s", name)
}

func TestSyncManagerTwoDevicesMerge(t *testing.T) {
	srv, remoteContent := newGistServer(t)

	first := newSyncTestApp(t, t.TempDir())
	first.sync.state.GistID = "g1"
	first.sync.gists = &gh.GistClient{BaseURL: srv.URL}
	saveSyncConnection(t, first, "alpha", "10.0.0.1")

	if err := first.sync.tick(context.Background()); err != nil {
		t.Fatalf("首次同步失败: %v", err)
	}
	if !strings.Contains(remoteContent(), "alpha") {
		t.Fatalf("首次同步未上传连接: %s", remoteContent())
	}
	if first.SyncStatus().LastSuccessAt.IsZero() {
		t.Fatal("同步成功后应记录时间")
	}

	second := newSyncTestApp(t, t.TempDir())
	second.sync.state.GistID = "g1"
	second.sync.gists = &gh.GistClient{BaseURL: srv.URL}
	saveSyncConnection(t, second, "beta", "10.0.0.2")
	if err := second.sync.tick(context.Background()); err != nil {
		t.Fatalf("第二台设备同步失败: %v", err)
	}
	content := remoteContent()
	if !strings.Contains(content, "alpha") || !strings.Contains(content, "beta") {
		t.Fatalf("双端新增应合并: %s", content)
	}
	conns, err := second.ListConnections()
	if err != nil || len(conns) != 2 {
		t.Fatalf("第二台设备应看到两台连接: %+v %v", conns, err)
	}
	queries, err := second.ListSavedQueries()
	if err != nil || len(queries) != 2 {
		t.Fatalf("第二台设备应看到两条收藏: %+v %v", queries, err)
	}

	// 第一台设备随后同步，应把远端变化拉回本地。
	if err := first.sync.tick(context.Background()); err != nil {
		t.Fatalf("拉取远端失败: %v", err)
	}
	conns, err = first.ListConnections()
	if err != nil || len(conns) != 2 {
		t.Fatalf("第一台设备应看到合并后的连接: %+v %v", conns, err)
	}

	// 没有变化时再次同步不应重写远端。
	before := remoteContent()
	if err := first.sync.tick(context.Background()); err != nil {
		t.Fatalf("空闲同步失败: %v", err)
	}
	if remoteContent() != before {
		t.Fatal("无变化时的同步不应重写远端")
	}
}

func TestSyncEventJSONFieldsDoNotCollide(t *testing.T) {
	event := SyncEvent{
		SyncStatus:   SyncStatus{LoggedIn: true, Login: "octocat"},
		LoginSession: &LoginSession{UserCode: "ABCD1234", Status: "pending"},
	}
	b, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got["login"] != "octocat" {
		t.Fatalf("login 字段应是 GitHub 用户名: %s", b)
	}
	session, ok := got["login_session"].(map[string]any)
	if !ok || session["user_code"] != "ABCD1234" {
		t.Fatalf("login_session 字段应保留设备码信息: %s", b)
	}
}

func TestSyncManagerLogoutClearsState(t *testing.T) {
	core := newSyncTestApp(t, t.TempDir())
	core.sync.state.GistID = "g1"
	core.sync.state.LastSuccessAt = time.Now()
	if err := core.SyncLogout(); err != nil {
		t.Fatal(err)
	}
	status := core.SyncStatus()
	if status.LoggedIn || status.GistID != "" || !status.LastSuccessAt.IsZero() {
		t.Fatalf("退出登录后状态应清空: %+v", status)
	}
	if core.sync.hasToken() {
		t.Fatal("退出登录应删除本地 token")
	}
	if core.sync.hasPassword() {
		t.Fatal("退出登录应删除本地同步密码")
	}
}

func TestSyncIdleTickDoesNotCancelDeviceLogin(t *testing.T) {
	core := newSyncTestApp(t, t.TempDir())
	if err := core.Secrets.Delete(oauthTokenKey); err != nil {
		t.Fatal(err)
	}
	core.sync.login = &loginState{
		deviceCode: "dc1", userCode: "ABCD1234", interval: time.Second,
		expiresAt: time.Now().Add(10 * time.Minute), status: "pending",
	}

	// 后台定时同步在未登录时空转，不应干扰正在进行的设备码授权。
	if err := core.sync.tick(context.Background()); err == nil {
		t.Fatal("未登录时 tick 应返回认证错误")
	}
	if core.sync.login == nil || core.sync.login.deviceCode != "dc1" {
		t.Fatal("后台 tick 不应清除进行中的设备码登录会话")
	}
	if status := core.SyncStatus(); status.LoggedIn || strings.Contains(status.LastError, "授权已过期") {
		t.Fatalf("未登录空转不应写入过期错误: %+v", status)
	}
}

func TestSyncDeviceLoginRefreshesStatusAfterIdleTick(t *testing.T) {
	core := newSyncTestApp(t, t.TempDir())
	if err := core.Secrets.Delete(oauthTokenKey); err != nil {
		t.Fatal(err)
	}
	core.sync.state.LastError = "旧错误"
	core.sync.login = &loginState{
		deviceCode: "dc1", userCode: "ABCD1234", interval: time.Second,
		expiresAt: time.Now().Add(10 * time.Minute), status: "pending",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/access_token"):
			_, _ = io.WriteString(w, `{"access_token":"tok_new","refresh_token":"ref_new","expires_in":28800}`)
		case strings.HasSuffix(r.URL.Path, "/user"):
			_, _ = io.WriteString(w, `{"login":"octocat"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	core.sync.oauth = &gh.OAuthClient{ClientID: "cid", TokenURL: srv.URL + "/login/oauth/access_token", UserURL: srv.URL + "/user"}

	_ = core.sync.tick(context.Background()) // 后台未登录空转不应破坏授权会话

	session, err := core.sync.LoginPoll()
	if err != nil || session.Status != "success" {
		t.Fatalf("授权应完成: %+v %v", session, err)
	}
	status := core.SyncStatus()
	if !status.LoggedIn || status.Login != "octocat" || status.LastError != "" || status.State == "login" {
		t.Fatalf("授权完成后状态应刷新: %+v", status)
	}
}

func TestSyncCryptoEnvelope(t *testing.T) {
	plain := `{"schema":1,"connections":[{"name":"alpha"}]}`
	sealed, err := sealSyncContent(plain, "secret123")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sealed, syncEnvelopePrefix) {
		t.Fatalf("加密后应带信封前缀: %s", sealed)
	}
	if strings.Contains(sealed, "alpha") {
		t.Fatal("密文中不应出现明文连接名")
	}
	got, err := openSyncContent(sealed, "secret123")
	if err != nil || got != plain {
		t.Fatalf("正确密码应还原内容: %q, %v", got, err)
	}
	if _, err := openSyncContent(sealed, "wrong123"); !errors.Is(err, errSyncPasswordInvalid) {
		t.Fatalf("错误密码应报密码错误: %v", err)
	}
	if _, err := openSyncContent(sealed, ""); !errors.Is(err, errSyncPasswordRequired) {
		t.Fatalf("缺少密码应提示先填写: %v", err)
	}
	// 旧版明文 Gist 继续可读。
	if got, err := openSyncContent(plain, ""); err != nil || got != plain {
		t.Fatalf("明文内容应原样返回: %q, %v", got, err)
	}
}

func TestSyncManagerPasswordSync(t *testing.T) {
	srv, remoteContent := newGistServer(t)

	first := newSyncTestApp(t, t.TempDir())
	first.sync.state.GistID = "g1"
	first.sync.gists = &gh.GistClient{BaseURL: srv.URL}
	saveSyncConnection(t, first, "alpha", "10.0.0.1")
	setSyncConnectionPassword(t, first, "alpha", "db-pass-1")

	// 口令不设任何长度限制。
	if err := first.sync.SetPassword("x"); err != nil {
		t.Fatalf("单字符口令应被接受: %v", err)
	}
	if !first.SyncStatus().PasswordEnabled {
		t.Fatal("设置口令后状态应显示已启用")
	}
	if err := first.sync.SetPasswordSync(true); err != nil {
		t.Fatal(err)
	}
	if !first.SyncStatus().SyncPasswords {
		t.Fatal("开关状态应同步到界面")
	}
	if err := first.sync.tick(context.Background()); err != nil {
		t.Fatalf("首次同步失败: %v", err)
	}
	content := remoteContent()
	if !strings.Contains(content, "alpha") || !strings.Contains(content, "select 1") {
		t.Fatalf("连接与收藏应保持明文: %s", content)
	}
	var payload domain.SyncPayload
	if err := json.Unmarshal([]byte(content), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Connections) != 1 || len(payload.Passwords) != 1 {
		t.Fatalf("载荷应含一条连接和一个密码密文: %+v", payload)
	}
	sealed := payload.Passwords[payload.Connections[0].ID]
	if !strings.HasPrefix(sealed, syncEnvelopePrefix) || strings.Contains(sealed, "db-pass-1") {
		t.Fatalf("只有密码应被加密: %s", sealed)
	}

	// 第二台设备用相同口令应能解密密码。
	second := newSyncTestApp(t, t.TempDir())
	second.sync.state.GistID = "g1"
	second.sync.gists = &gh.GistClient{BaseURL: srv.URL}
	if err := second.sync.SetPassword("x"); err != nil {
		t.Fatal(err)
	}
	if err := second.sync.SetPasswordSync(true); err != nil {
		t.Fatal(err)
	}
	if err := second.sync.tick(context.Background()); err != nil {
		t.Fatalf("第二台设备同步失败: %v", err)
	}
	conns, err := second.ListConnections()
	if err != nil || len(conns) != 1 {
		t.Fatalf("第二台设备应看到连接: %+v %v", conns, err)
	}
	got, err := second.Secrets.Get(conns[0].SecretKey())
	if err != nil || got != "db-pass-1" {
		t.Fatalf("连接密码应解密回本机凭证库: %q %v", got, err)
	}

	// 未开启开关的设备仍能同步连接与收藏（明文），只是不拿密码。
	third := newSyncTestApp(t, t.TempDir())
	third.sync.state.GistID = "g1"
	third.sync.gists = &gh.GistClient{BaseURL: srv.URL}
	if err := third.sync.tick(context.Background()); err != nil {
		t.Fatalf("未设置口令的设备应能同步明文数据: %v", err)
	}
	conns3, err := third.ListConnections()
	if err != nil || len(conns3) != 1 {
		t.Fatalf("第三台设备应看到连接: %+v %v", conns3, err)
	}

	// 换口令不需要旧口令读取远端；换成新口令后仍可解密。
	if err := first.sync.SetPassword("y"); err != nil {
		t.Fatal(err)
	}
	if err := first.sync.tick(context.Background()); err != nil {
		t.Fatalf("换口令后重传失败: %v", err)
	}
	if err := second.sync.SetPassword("y"); err != nil {
		t.Fatal(err)
	}
	if err := second.sync.tick(context.Background()); err != nil {
		t.Fatalf("换口令后第二台设备同步失败: %v", err)
	}
	got, err = second.Secrets.Get(conns[0].SecretKey())
	if err != nil || got != "db-pass-1" {
		t.Fatalf("换口令后仍应解出密码: %q %v", got, err)
	}

	// 关闭开关后载荷不再包含密码，连接与收藏照常同步。
	if err := first.sync.SetPasswordSync(false); err != nil {
		t.Fatal(err)
	}
	if err := first.sync.tick(context.Background()); err != nil {
		t.Fatalf("关闭密码同步后同步失败: %v", err)
	}
	var finalPayload domain.SyncPayload
	if err := json.Unmarshal([]byte(remoteContent()), &finalPayload); err != nil {
		t.Fatal(err)
	}
	if len(finalPayload.Passwords) != 0 || !strings.Contains(remoteContent(), "alpha") {
		t.Fatalf("关闭后不应再同步密码: %+v", finalPayload.Passwords)
	}
}

func TestSyncPasswordPersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	first := newSyncTestApp(t, dir)
	if err := first.sync.SetPassword("secret"); err != nil {
		t.Fatal(err)
	}
	if !first.SyncStatus().PasswordEnabled {
		t.Fatal("设置后状态应为已启用")
	}
	// 模拟应用重启：重新构建 App 与 SyncManager，复用同一凭证库。
	second := newSyncTestApp(t, dir)
	if !second.SyncStatus().PasswordEnabled {
		t.Fatal("重启后状态应仍为已启用")
	}
	got, err := second.SyncPassword()
	if err != nil || got != "secret" {
		t.Fatalf("重启后应能读回口令明文: %q %v", got, err)
	}
}

func TestSyncTokenRotateBeforeExpiry(t *testing.T) {
	core := newSyncTestApp(t, t.TempDir())
	if err := core.Secrets.Put(oauthRefreshTokenKey, "ref_1"); err != nil {
		t.Fatal(err)
	}
	if err := core.Secrets.Put(oauthExpiresAtKey, time.Now().Add(90*time.Second).UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	var forms []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		forms = append(forms, string(b))
		_, _ = io.WriteString(w, `{"access_token":"tok_2","refresh_token":"ref_2","expires_in":28800}`)
	}))
	defer srv.Close()
	core.sync.oauth = &gh.OAuthClient{TokenURL: srv.URL}

	token, err := core.sync.token()
	if err != nil || token != "tok_2" {
		t.Fatalf("到期前应主动轮换: %q %v", token, err)
	}
	if len(forms) != 1 || !strings.Contains(forms[0], "grant_type=refresh_token") ||
		!strings.Contains(forms[0], "refresh_token=ref_1") || strings.Contains(forms[0], "client_secret") {
		t.Fatalf("刷新请求参数错误: %v", forms)
	}
	access, err := core.Secrets.Get(oauthTokenKey)
	if err != nil || access != "tok_2" {
		t.Fatalf("新 access token 未保存: %q %v", access, err)
	}
	refresh, err := core.Secrets.Get(oauthRefreshTokenKey)
	if err != nil || refresh != "ref_2" {
		t.Fatalf("新 refresh token 未保存: %q %v", refresh, err)
	}
	if at := core.sync.tokenExpiresAt(); at.IsZero() || time.Until(at) < time.Hour {
		t.Fatalf("新到期时间未保存: %s", at)
	}
	if token, err := core.sync.token(); err != nil || token != "tok_2" || len(forms) != 1 {
		t.Fatalf("未临近到期不应重复刷新: %q %v (%d 次)", token, err, len(forms))
	}
}

func TestSyncBadRefreshClearsAuthorization(t *testing.T) {
	core := newSyncTestApp(t, t.TempDir())
	core.sync.state.Login = "octocat"
	core.sync.state.GistID = "g1"
	if err := core.Secrets.Put(oauthRefreshTokenKey, "stale"); err != nil {
		t.Fatal(err)
	}
	if err := core.Secrets.Put(oauthExpiresAtKey, time.Now().Add(time.Minute).UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"error":"bad_refresh_token"}`)
	}))
	defer srv.Close()
	core.sync.oauth = &gh.OAuthClient{TokenURL: srv.URL}

	_, err := core.sync.token()
	if err == nil || !strings.Contains(err.Error(), "请重新登录") {
		t.Fatalf("refresh token 失效应提示重新登录: %v", err)
	}
	status := core.SyncStatus()
	if status.LoggedIn || status.Login != "" || status.GistID != "" {
		t.Fatalf("授权失效后应清理登录状态: %+v", status)
	}
	if status.LastError != "GitHub 授权已过期，请重新登录" {
		t.Fatalf("状态应展示过期原因: %q", status.LastError)
	}
	for _, key := range []string{oauthTokenKey, oauthRefreshTokenKey, oauthExpiresAtKey} {
		if _, err := core.Secrets.Get(key); !errors.Is(err, credential.ErrNotFound) {
			t.Fatalf("%s 应被清除: %v", key, err)
		}
	}
}

func TestSyncGist401RefreshesToken(t *testing.T) {
	content := ""
	etag := `"v0"`
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.Header.Get("Authorization") {
		case "Bearer tok":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"message":"Bad credentials"}`)
			return
		case "Bearer tok_2":
		default:
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.RawQuery == "per_page=100":
			_, _ = io.WriteString(w, `[]`)
		case r.Method == http.MethodGet:
			w.Header().Set("ETag", etag)
			doc := map[string]any{"id": "g1", "files": map[string]any{gh.SyncFileName: map[string]string{"content": content}}}
			_ = json.NewEncoder(w).Encode(doc)
		case r.Method == http.MethodPatch:
			var body struct {
				Files map[string]struct {
					Content string `json:"content"`
				} `json:"files"`
			}
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &body)
			content = body.Files[gh.SyncFileName].Content
			etag = `"v2"`
			w.Header().Set("ETag", etag)
			_, _ = io.WriteString(w, `{"id":"g1"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	core := newSyncTestApp(t, t.TempDir())
	core.sync.state.GistID = "g1"
	refreshes := 0
	core.sync.gists = &gh.GistClient{BaseURL: srv.URL, RefreshToken: func(context.Context) (string, error) {
		refreshes++
		if err := core.sync.storeToken(gh.Token{
			AccessToken: "tok_2", RefreshToken: "ref_2", ExpiresAt: time.Now().Add(time.Hour),
		}); err != nil {
			return "", err
		}
		return "tok_2", nil
	}}
	saveSyncConnection(t, core, "alpha", "10.0.0.1")
	if err := core.sync.tick(context.Background()); err != nil {
		t.Fatalf("401 后刷新重放应完成同步: %v", err)
	}
	if refreshes == 0 || !strings.Contains(content, "alpha") {
		t.Fatalf("刷新重放失败: refresh=%d content=%s", refreshes, content)
	}
	access, err := core.Secrets.Get(oauthTokenKey)
	if err != nil || access != "tok_2" {
		t.Fatalf("401 刷新后应保存新 token: %q %v", access, err)
	}
}
