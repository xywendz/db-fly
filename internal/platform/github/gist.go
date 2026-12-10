package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// SyncFileName 是私有 Gist 中保存同步载荷的文件名。
	SyncFileName = "db-fly-sync.json"
	// GistDescription 含固定标记，便于在多台设备间自动发现同一个 Gist。
	GistDescription = "db-fly sync data (v1) - do not edit manually"
	// gistMarker 用于从账号 Gist 列表中识别本项目创建的文件。
	gistMarker = "db-fly sync data (v1)"

	GistsEndpoint = "https://api.github.com/gists"
)

// ErrGistConflict 表示写入前校验失败：远端在读取后被其他设备改动。
var ErrGistConflict = errors.New("gist 版本冲突")

// RateLimitError 表示 GitHub API 配额用尽（主限流）或触发次限流（请求过于频繁）。
//
// 上层拿到它应当停止一切请求直到 ResetAt：GitHub 的主限流按小时窗口计算，
// 恢复前继续请求既拿不到数据，也会让「最近错误」被同一条消息刷屏。
type RateLimitError struct {
	Status    int
	Limit     int
	Remaining int
	// ResetAt 是本地推算的恢复时间；为零值时按「一分钟后再试」处理。
	ResetAt time.Time
	// Secondary 为 true 表示次限流（短时间内请求过多），通常几十秒即可恢复。
	Secondary bool
	Message   string
}

func (e *RateLimitError) Error() string {
	what := "GitHub API 速率限制已用尽"
	if e.Secondary {
		what = "GitHub API 请求过于频繁（触发次限流）"
	}
	if !e.ResetAt.IsZero() {
		what += "，将于 " + e.ResetAt.Local().Format("01-02 15:04") + " 自动恢复，请稍后重试"
	} else {
		what += "，请稍后重试"
	}
	if e.Limit > 0 {
		what += fmt.Sprintf("（每小时配额 %d，剩余 %d）", e.Limit, e.Remaining)
	}
	return what
}

// RetryAt 返回可以再次发起请求的时间点。
func (e *RateLimitError) RetryAt() time.Time {
	if e.ResetAt.IsZero() {
		return time.Now().Add(time.Minute)
	}
	return e.ResetAt
}

// Gist 是同步所需的最小信息。
type Gist struct {
	ID      string
	ETag    string
	Content string
	// NotModified 为 true 表示条件请求命中 304：远端内容与本地记录的 ETag 一致。
	// GitHub 对 304 响应不计入速率限制，空闲轮询因此几乎不消耗配额。
	NotModified bool
}

// TokenRefreshFunc 在 Gist 请求返回 401 时获取新的 access token。
type TokenRefreshFunc func(ctx context.Context) (string, error)

// GistClient 封装 Gist 的发现、读取、创建与乐观并发更新。
type GistClient struct {
	HTTP    *http.Client
	BaseURL string
	// RefreshToken 为空时不处理 401，保持原有行为。
	RefreshToken TokenRefreshFunc
}

func (c *GistClient) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 20 * time.Second}
}

func (c *GistClient) endpoint(path string) string {
	base := strings.TrimSpace(c.BaseURL)
	if base == "" {
		base = GistsEndpoint
	}
	return strings.TrimRight(base, "/") + path
}

// Discover 在用户 Gist 列表里查找本项目创建的 Gist（按 description 标记）。
// 多设备登录同一账号时可自动找到同一个 Gist，无需手工复制 ID。
func (c *GistClient) Discover(ctx context.Context, token string) (string, error) {
	resp, err := c.request(ctx, http.MethodGet, "?per_page=100", token, nil, nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", c.statusError(resp)
	}
	var list []struct {
		ID          string `json:"id"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&list); err != nil {
		return "", fmt.Errorf("解析 Gist 列表失败: %w", err)
	}
	var found []string
	for _, g := range list {
		if strings.Contains(g.Description, gistMarker) && g.ID != "" {
			found = append(found, g.ID)
		}
	}
	if len(found) == 0 {
		return "", nil
	}
	if len(found) > 1 {
		return "", fmt.Errorf("发现 %d 个同步 Gist，请在设置页手动指定 Gist ID", len(found))
	}
	return found[0], nil
}

// Get 读取指定 Gist 中的同步文件，同时返回 ETag 供写入前并发校验使用。
func (c *GistClient) Get(ctx context.Context, token, id string) (Gist, error) {
	return c.get(ctx, token, id, "")
}

// GetIfChanged 用 If-None-Match 做条件读取：远端 ETag 与 etag 一致时返回
// Gist{NotModified: true}，且该 304 响应不计入 GitHub 速率限制。
// etag 为空时退化为普通 Get。
func (c *GistClient) GetIfChanged(ctx context.Context, token, id, etag string) (Gist, error) {
	return c.get(ctx, token, id, etag)
}

func (c *GistClient) get(ctx context.Context, token, id, etag string) (Gist, error) {
	var headers map[string]string
	if etag != "" {
		headers = map[string]string{"If-None-Match": etag}
	}
	resp, err := c.request(ctx, http.MethodGet, "/"+id, token, nil, headers)
	if err != nil {
		return Gist{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified {
		return Gist{ID: id, ETag: etag, NotModified: true}, nil
	}
	if resp.StatusCode == http.StatusNotFound {
		return Gist{}, fmt.Errorf("Gist %s 不存在或无权访问", id)
	}
	// 兼容端点可能拒绝条件请求头：去掉后重放一次，避免把 400 当成业务错误。
	if resp.StatusCode == http.StatusBadRequest && etag != "" {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		_ = resp.Body.Close()
		return c.get(ctx, token, id, "")
	}
	if resp.StatusCode != http.StatusOK {
		return Gist{}, c.statusError(resp)
	}
	var doc struct {
		ID    string `json:"id"`
		Files map[string]struct {
			Content string `json:"content"`
		} `json:"files"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&doc); err != nil {
		return Gist{}, fmt.Errorf("解析 Gist 失败: %w", err)
	}
	file, ok := doc.Files[SyncFileName]
	if !ok {
		return Gist{}, fmt.Errorf("Gist %s 中没有 %s", id, SyncFileName)
	}
	return Gist{ID: id, ETag: resp.Header.Get("ETag"), Content: file.Content}, nil
}

// Create 创建一个私有 Gist 并写入初始载荷。
func (c *GistClient) Create(ctx context.Context, token, content string) (Gist, error) {
	body := map[string]any{
		"description": GistDescription,
		"public":      false,
		"files": map[string]any{
			SyncFileName: map[string]string{"content": content},
		},
	}
	resp, err := c.request(ctx, http.MethodPost, "", token, body, nil)
	if err != nil {
		return Gist{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return Gist{}, c.statusError(resp)
	}
	var doc struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&doc); err != nil {
		return Gist{}, fmt.Errorf("解析创建结果失败: %w", err)
	}
	if doc.ID == "" {
		return Gist{}, errors.New("GitHub 未返回 Gist ID")
	}
	return Gist{ID: doc.ID, ETag: resp.Header.Get("ETag"), Content: content}, nil
}

// Update 在写入前重新读取 Gist 校验 ETag，然后用普通 PATCH 更新。
//
// GitHub 的 Gist PATCH 接口不支持 If-Match 等条件请求头，直接携带会返回
// 400 "Conditional request headers are not allowed in unsafe requests"。
// 这里改为读后校验：如果 ETag 已变化，说明另一台设备刚写过，交回上层重新合并。
func (c *GistClient) Update(ctx context.Context, token, id, expectedETag, content string) (Gist, error) {
	if expectedETag != "" {
		if err := c.probe(ctx, token, id, expectedETag); err != nil {
			return Gist{}, err
		}
	}

	body := map[string]any{
		"description": GistDescription,
		"files": map[string]any{
			SyncFileName: map[string]string{"content": content},
		},
	}
	resp, err := c.request(ctx, http.MethodPatch, "/"+id, token, body, nil)
	if err != nil {
		return Gist{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusPreconditionFailed || resp.StatusCode == http.StatusConflict {
		return Gist{}, ErrGistConflict
	}
	if resp.StatusCode != http.StatusOK {
		return Gist{}, c.statusError(resp)
	}

	etag := resp.Header.Get("ETag")
	if etag == "" {
		// 某些兼容端点在 PATCH 响应中不带 ETag，回读一次以保证下次能检测远端变更。
		if latest, getErr := c.Get(ctx, token, id); getErr == nil {
			etag = latest.ETag
		}
	}
	return Gist{ID: id, ETag: etag, Content: content}, nil
}

// probe 校验远端是否仍停留在 expectedETag 版本。
// 走条件请求：未变化时是 304，不计入速率限制；有变化则返回 ErrGistConflict。
func (c *GistClient) probe(ctx context.Context, token, id, expectedETag string) error {
	current, err := c.GetIfChanged(ctx, token, id, expectedETag)
	if err != nil {
		return err
	}
	if current.NotModified {
		return nil
	}
	if current.ETag != "" && current.ETag != expectedETag {
		return ErrGistConflict
	}
	return nil
}

func setAuthHeaders(req *http.Request, token string) {
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
}

// request 是 Gist 所有网络操作的统一入口：access token 过期时刷新一次并重放。
// body 是每次重新编码的 map，可安全重放；只重放一次避免死循环。
func (c *GistClient) request(ctx context.Context, method, path, token string, body any,
	headers map[string]string) (*http.Response, error) {
	resp, err := c.do(ctx, method, path, token, body, headers)
	if err != nil || resp.StatusCode != http.StatusUnauthorized || c.RefreshToken == nil {
		return resp, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	_ = resp.Body.Close()
	refreshed, err := c.RefreshToken(ctx)
	if err != nil {
		return nil, err
	}
	return c.do(ctx, method, path, refreshed, body, headers)
}

func (c *GistClient) do(ctx context.Context, method, path, token string, body any,
	headers map[string]string) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint(path), reader)
	if err != nil {
		return nil, err
	}
	setAuthHeaders(req, token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// 条件请求头只用于安全方法（GET）；GitHub 对 PATCH/POST 携带 If-Match 会返回 400。
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	return c.httpClient().Do(req)
}

// statusError 把非预期响应翻译成可读错误：限流返回 *RateLimitError，
// 其余情况优先取 GitHub 返回的 message 字段，而不是把整段 JSON 直接抛给用户。
func (c *GistClient) statusError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	message := githubMessage(body)
	if limited, ok := rateLimitError(resp, message); ok {
		return limited
	}
	if message != "" {
		return fmt.Errorf("GitHub Gist 请求失败: HTTP %d: %s", resp.StatusCode, message)
	}
	return fmt.Errorf("GitHub Gist 请求失败: HTTP %d", resp.StatusCode)
}

// githubMessage 提取 GitHub 错误响应中的 message 字段；非 JSON 响应退化为截断原文。
func githubMessage(body []byte) string {
	var doc struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &doc); err == nil && strings.TrimSpace(doc.Message) != "" {
		return strings.TrimSpace(doc.Message)
	}
	text := strings.TrimSpace(string(body))
	if len(text) > 200 {
		text = text[:200] + "…"
	}
	return text
}

// rateLimitError 根据响应头与错误消息判断是否为限流，并推算恢复时间。
// 主限流看 X-RateLimit-Remaining=0 + X-RateLimit-Reset；次限流看 Retry-After。
func rateLimitError(resp *http.Response, message string) (*RateLimitError, bool) {
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusTooManyRequests {
		return nil, false
	}
	limit, _ := strconv.Atoi(resp.Header.Get("X-RateLimit-Limit"))
	remaining, hasRemaining := headerInt(resp.Header, "X-RateLimit-Remaining")
	primary := hasRemaining && remaining == 0
	retryAfter := retryAfterHeader(resp.Header)
	lower := strings.ToLower(message)
	secondary := retryAfter > 0 ||
		strings.Contains(lower, "secondary rate limit") ||
		strings.Contains(lower, "abuse detection")
	if !primary && !secondary {
		return nil, false
	}

	limited := &RateLimitError{
		Status: resp.StatusCode, Limit: limit, Remaining: remaining,
		Secondary: !primary, Message: message,
	}
	if reset, ok := headerInt64(resp.Header, "X-RateLimit-Reset"); ok && reset > 0 {
		limited.ResetAt = time.Unix(reset, 0)
	}
	if retryAfter > 0 {
		at := time.Now().Add(retryAfter)
		if limited.ResetAt.IsZero() || at.After(limited.ResetAt) {
			limited.ResetAt = at
		}
	}
	if limited.ResetAt.IsZero() {
		limited.ResetAt = time.Now().Add(time.Minute)
	}
	return limited, true
}

func headerInt(header http.Header, key string) (int, bool) {
	value, err := strconv.Atoi(strings.TrimSpace(header.Get(key)))
	if err != nil {
		return 0, false
	}
	return value, true
}

func headerInt64(header http.Header, key string) (int64, bool) {
	value, err := strconv.ParseInt(strings.TrimSpace(header.Get(key)), 10, 64)
	if err != nil {
		return 0, false
	}
	return value, true
}

// retryAfterHeader 支持两种写法：秒数，或 HTTP 日期。
func retryAfterHeader(header http.Header) time.Duration {
	raw := strings.TrimSpace(header.Get("Retry-After"))
	if raw == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(raw); err == nil {
		if seconds <= 0 {
			return 0
		}
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(raw); err == nil {
		if d := time.Until(at); d > 0 {
			return d
		}
	}
	return 0
}
