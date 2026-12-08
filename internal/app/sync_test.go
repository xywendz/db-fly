package app

import (
	"context"
	"encoding/json"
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
}
