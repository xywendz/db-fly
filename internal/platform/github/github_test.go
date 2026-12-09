package github

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClientIDResolution(t *testing.T) {
	original := ClientID
	defer func() { ClientID = original }()

	ClientID = "bundled"
	t.Setenv(ClientIDEnv, "")
	if got := ClientIDValue(); got != "bundled" {
		t.Fatalf("built-in Client ID = %q, want bundled", got)
	}

	t.Setenv(ClientIDEnv, "  from-env  ")
	if got := ClientIDValue(); got != "from-env" {
		t.Fatalf("env Client ID = %q, want from-env", got)
	}

	t.Setenv(ClientIDEnv, "   ")
	if got := ClientIDValue(); got != "bundled" {
		t.Fatalf("blank env should fall back, got %q", got)
	}

	t.Setenv(ClientIDEnv, "from-env")
	explicit := &OAuthClient{ClientID: "explicit"}
	if got := explicit.clientID(); got != "explicit" {
		t.Fatalf("explicit Client ID = %q, want explicit", got)
	}
	if got := (&OAuthClient{}).clientID(); got != "from-env" {
		t.Fatalf("implicit Client ID = %q, want from-env", got)
	}
}

func TestDeviceFlowAndExchange(t *testing.T) {
	var authForm, tokenForm string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/device/code"):
			b, _ := io.ReadAll(r.Body)
			authForm = string(b)
			_, _ = io.WriteString(w, `{"device_code":"dc1","user_code":"ABCD1234","verification_uri":"https://github.com/login/device","expires_in":900,"interval":5}`)
		case strings.HasSuffix(r.URL.Path, "/access_token"):
			b, _ := io.ReadAll(r.Body)
			tokenForm = string(b)
			if strings.Contains(tokenForm, "badcode") {
				_, _ = io.WriteString(w, `{"error":"access_denied"}`)
				return
			}
			_, _ = io.WriteString(w, `{"access_token":"tok_1","refresh_token":"ref_1","expires_in":28800,"token_type":"bearer","scope":"gist"}`)
		case strings.HasSuffix(r.URL.Path, "/user"):
			if r.Header.Get("Authorization") != "Bearer tok_1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, `{"login":"octocat"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := &OAuthClient{ClientID: "cid", DeviceCodeURL: srv.URL + "/login/device/code", TokenURL: srv.URL + "/login/oauth/access_token", UserURL: srv.URL + "/user"}
	auth, err := client.StartDeviceFlow(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if auth.UserCode != "ABCD1234" || auth.Interval != 5 {
		t.Fatalf("设备码解析异常: %+v", auth)
	}
	if !strings.Contains(authForm, "client_id=cid") || !strings.Contains(authForm, "scope=gist") {
		t.Fatalf("设备码请求参数异常: %s", authForm)
	}
	if got := FormatUserCode(auth.UserCode); got != "ABCD-1234" {
		t.Fatalf("验证码格式化异常: %s", got)
	}

	token, err := client.Exchange(context.Background(), auth.DeviceCode)
	if err != nil || token != "tok_1" {
		t.Fatalf("换取 token 失败: %q %v", token, err)
	}
	if !strings.Contains(tokenForm, "grant_type=urn%3Aietf%3Aparams%3Aoauth%3Agrant-type%3Adevice_code") {
		t.Fatalf("grant_type 错误: %s", tokenForm)
	}
	full, err := client.ExchangeToken(context.Background(), auth.DeviceCode)
	if err != nil || full.AccessToken != "tok_1" || full.RefreshToken != "ref_1" || full.ExpiresAt.IsZero() {
		t.Fatalf("完整 token 解析失败: %+v %v", full, err)
	}
	if _, err := client.Exchange(context.Background(), "badcode"); err != ErrAccessDenied {
		t.Fatalf("access_denied 应返回对应哨兵错误，得到 %v", err)
	}
	login, err := client.Login(context.Background(), token)
	if err != nil || login != "octocat" {
		t.Fatalf("读取登录名失败: %q %v", login, err)
	}
}

func TestExchangePendingStates(t *testing.T) {
	cases := []struct {
		body string
		want error
	}{
		{`{"error":"authorization_pending"}`, ErrAuthorizationPending},
		{`{"error":"slow_down"}`, ErrSlowDown},
		{`{"error":"expired_token"}`, ErrExpiredToken},
	}
	for _, tc := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, tc.body)
		}))
		client := &OAuthClient{ClientID: "cid", TokenURL: srv.URL}
		_, err := client.Exchange(context.Background(), "dc")
		if err != tc.want {
			t.Fatalf("%s: want %v, got %v", tc.body, tc.want, err)
		}
		srv.Close()
	}
}

func TestGistDiscoverGetCreateUpdate(t *testing.T) {
	const content = `{"schema":1}`
	currentContent := content
	currentETag := `"v7"`
	var conditional string
	var created map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		// GitHub rejects conditional headers on unsafe methods unless the
		// endpoint explicitly supports them. No request from this client
		// should carry one.
		for _, header := range []string{"If-Match", "If-None-Match", "If-Modified-Since", "If-Unmodified-Since", "If-Range"} {
			if value := r.Header.Get(header); value != "" {
				conditional = header + "=" + value
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"message":"Conditional request headers are not allowed in unsafe requests"}`)
				return
			}
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/":
			_, _ = io.WriteString(w, `[{"id":"g1","description":"other"},{"id":"g2","description":"`+gistMarker+` (managed)"}]`)
		case r.Method == http.MethodGet && r.URL.Path == "/g2":
			w.Header().Set("ETag", currentETag)
			doc := map[string]any{"id": "g2", "files": map[string]any{SyncFileName: map[string]string{"content": currentContent}}}
			_ = json.NewEncoder(w).Encode(doc)
		case r.Method == http.MethodPost && r.URL.Path == "/":
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &created)
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"id":"g3"}`)
		case r.Method == http.MethodPatch && r.URL.Path == "/g2":
			b, _ := io.ReadAll(r.Body)
			var body struct {
				Files map[string]struct {
					Content string `json:"content"`
				} `json:"files"`
			}
			if err := json.Unmarshal(b, &body); err != nil {
				t.Errorf("解析 PATCH 失败: %v", err)
			}
			currentContent = body.Files[SyncFileName].Content
			currentETag = `"v8"`
			w.Header().Set("ETag", currentETag)
			_, _ = io.WriteString(w, `{"id":"g2"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := &GistClient{BaseURL: srv.URL}
	id, err := client.Discover(context.Background(), "tok")
	if err != nil || id != "g2" {
		t.Fatalf("发现 Gist 失败: %q %v", id, err)
	}
	gist, err := client.Get(context.Background(), "tok", id)
	if err != nil || gist.Content != content || gist.ETag != `"v7"` {
		t.Fatalf("读取 Gist 失败: %+v %v", gist, err)
	}
	if _, err := client.Update(context.Background(), "tok", id, `"stale"`, content); err != ErrGistConflict {
		t.Fatalf("写入前版本校验失败应返回冲突错误，得到 %v", err)
	}
	updated, err := client.Update(context.Background(), "tok", id, gist.ETag, content)
	if err != nil || updated.ETag != `"v8"` {
		t.Fatalf("更新 Gist 失败: %+v %v", updated, err)
	}
	if conditional != "" {
		t.Fatalf("请求不应携带条件头: %s", conditional)
	}

	g3, err := client.Create(context.Background(), "tok", content)
	if err != nil || g3.ID != "g3" {
		t.Fatalf("创建 Gist 失败: %+v %v", g3, err)
	}
	if created["public"] != false {
		t.Fatalf("Gist 必须是私有的: %+v", created)
	}
}

func TestRefreshToken(t *testing.T) {
	var forms []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		forms = append(forms, string(b))
		switch {
		case strings.Contains(string(b), "refresh_token=stale"):
			_, _ = io.WriteString(w, `{"error":"bad_refresh_token","error_description":"The token is invalid"}`)
		case strings.Contains(string(b), "refresh_token=misc"):
			_, _ = io.WriteString(w, `{"error":"unsupported_grant_type"}`)
		default:
			_, _ = io.WriteString(w, `{"access_token":"tok_2","refresh_token":"ref_2","expires_in":28800}`)
		}
	}))
	defer srv.Close()
	client := &OAuthClient{ClientID: "cid", TokenURL: srv.URL}

	tok, err := client.Refresh(context.Background(), "ref_1")
	if err != nil || tok.AccessToken != "tok_2" || tok.RefreshToken != "ref_2" || tok.ExpiresAt.IsZero() {
		t.Fatalf("刷新 token 失败: %+v %v", tok, err)
	}
	if len(forms) == 0 || !strings.Contains(forms[0], "grant_type=refresh_token") ||
		!strings.Contains(forms[0], "refresh_token=ref_1") || strings.Contains(forms[0], "client_secret") {
		t.Fatalf("刷新请求参数错误: %v", forms)
	}
	if _, err := client.Refresh(context.Background(), "stale"); err != ErrBadRefreshToken {
		t.Fatalf("bad_refresh_token 应返回哨兵错误: %v", err)
	}
	if _, err := client.Refresh(context.Background(), ""); err != ErrBadRefreshToken {
		t.Fatalf("空 refresh token 应返回哨兵错误: %v", err)
	}
	_, err = client.Refresh(context.Background(), "misc")
	var respErr *ResponseError
	if !errors.As(err, &respErr) || respErr.Code != "unsupported_grant_type" {
		t.Fatalf("未知错误应返回结构化错误: %v", err)
	}
}

func TestGistRefreshOnUnauthorized(t *testing.T) {
	oldRequests, newRequests := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Header.Get("Authorization") {
		case "Bearer old":
			oldRequests++
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"message":"Bad credentials"}`)
		case "Bearer new":
			newRequests++
			if r.Method == http.MethodGet && r.URL.Path == "/" {
				_, _ = io.WriteString(w, `[{"id":"g9","description":"`+gistMarker+`"}]`)
				return
			}
			_, _ = io.WriteString(w, `{"id":"g9"}`)
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer srv.Close()
	refreshes := 0
	client := &GistClient{BaseURL: srv.URL, RefreshToken: func(context.Context) (string, error) {
		refreshes++
		return "new", nil
	}}
	id, err := client.Discover(context.Background(), "old")
	if err != nil || id != "g9" {
		t.Fatalf("Discover 应刷新并重放: %q %v", id, err)
	}
	created, err := client.Create(context.Background(), "old", `{"schema":1}`)
	if err != nil || created.ID != "g9" {
		t.Fatalf("Create 应刷新并重放: %+v %v", created, err)
	}
	if refreshes != 2 || oldRequests != 2 || newRequests != 2 {
		t.Fatalf("每次 401 应刷新并只重放一次: refresh=%d old=%d new=%d", refreshes, oldRequests, newRequests)
	}

	failClient := &GistClient{BaseURL: srv.URL, RefreshToken: func(context.Context) (string, error) {
		return "", ErrBadRefreshToken
	}}
	if _, err := failClient.Discover(context.Background(), "old"); err != ErrBadRefreshToken {
		t.Fatalf("刷新失败应向上传递: %v", err)
	}
}
