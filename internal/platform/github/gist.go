package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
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

// Gist 是同步所需的最小信息。
type Gist struct {
	ID      string
	ETag    string
	Content string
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
	resp, err := c.request(ctx, http.MethodGet, "?per_page=100", token, nil)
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
	resp, err := c.request(ctx, http.MethodGet, "/"+id, token, nil)
	if err != nil {
		return Gist{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return Gist{}, fmt.Errorf("Gist %s 不存在或无权访问", id)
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
	resp, err := c.request(ctx, http.MethodPost, "", token, body)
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
		current, err := c.Get(ctx, token, id)
		if err != nil {
			return Gist{}, err
		}
		if current.ETag != "" && current.ETag != expectedETag {
			return Gist{}, ErrGistConflict
		}
	}

	body := map[string]any{
		"description": GistDescription,
		"files": map[string]any{
			SyncFileName: map[string]string{"content": content},
		},
	}
	resp, err := c.request(ctx, http.MethodPatch, "/"+id, token, body)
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

func setAuthHeaders(req *http.Request, token string) {
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
}

// request 是 Gist 所有网络操作的统一入口：access token 过期时刷新一次并重放。
// body 是每次重新编码的 map，可安全重放；只重放一次避免死循环。
func (c *GistClient) request(ctx context.Context, method, path, token string, body any) (*http.Response, error) {
	resp, err := c.do(ctx, method, path, token, body)
	if err != nil || resp.StatusCode != http.StatusUnauthorized || c.RefreshToken == nil {
		return resp, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	_ = resp.Body.Close()
	refreshed, err := c.RefreshToken(ctx)
	if err != nil {
		return nil, err
	}
	return c.do(ctx, method, path, refreshed, body)
}

func (c *GistClient) do(ctx context.Context, method, path, token string, body any) (*http.Response, error) {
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
	// 非安全方法绝不携带 If-Match 等条件头，GitHub 会返回 400。
	return c.httpClient().Do(req)
}

func (c *GistClient) statusError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return fmt.Errorf("GitHub Gist 请求失败: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
}
