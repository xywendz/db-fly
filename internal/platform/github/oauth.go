// Package github 只封装本项目需要的 GitHub HTTP API：设备码授权与私有 Gist。
//
// 不引入 oauth2 依赖：GitHub 的设备码流程用标准库即可完成，
// 也能把 pending / slow_down / expired / denied 这些状态原样交给上层。
package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	// DeviceCodeEndpoint 与 TokenEndpoint 使用 GitHub 官方 OAuth 地址。
	DeviceCodeEndpoint = "https://github.com/login/device/code"
	TokenEndpoint      = "https://github.com/login/oauth/access_token"
	UserEndpoint       = "https://api.github.com/user"

	// Scope 只申请 Gist 读写权限。GitHub 的 gist scope 覆盖账号下所有 Gist，
	// 这一点必须在登录界面明示。
	Scope = "gist"

	// ClientIDEnv 允许开发/自构建/企业分叉时覆盖 Client ID；无需 Client Secret。
	ClientIDEnv = "DB_FLY_GITHUB_CLIENT_ID"

	// BundledClientID 是随二进制分发的 OAuth App Client ID。
	// Client ID 按 OAuth 设计属于公开值；Client Secret 绝不写入仓库。
	// 自构建时可通过环境变量或 -ldflags 注入自己的 Client ID。
	BundledClientID = "Ov23liMBvMg9wbFgQZpJ"
)

// ClientID 可由构建脚本通过 -ldflags 注入，默认取 BundledClientID；
// 运行时环境变量 ClientIDEnv 的优先级更高。
var ClientID = BundledClientID

// ClientIDValue 返回当前生效的 Client ID。
func ClientIDValue() string {
	if v := strings.TrimSpace(os.Getenv(ClientIDEnv)); v != "" {
		return v
	}
	return strings.TrimSpace(ClientID)
}

// 设备码轮询的几种非成功状态，上层据此决定等待、重试或终止。
var (
	ErrAuthorizationPending = errors.New("authorization_pending")
	ErrSlowDown             = errors.New("slow_down")
	ErrExpiredToken         = errors.New("expired_token")
	ErrAccessDenied         = errors.New("access_denied")
)

// DeviceAuth 是设备码授权的起始信息，展示给用户完成浏览器验证。
type DeviceAuth struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
}

// OAuthClient 实现 GitHub 设备码流程。
type OAuthClient struct {
	HTTP          *http.Client
	DeviceCodeURL string
	TokenURL      string
	UserURL       string
	ClientID      string
}

func (c *OAuthClient) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 15 * time.Second}
}

func (c *OAuthClient) clientID() string {
	if v := strings.TrimSpace(c.ClientID); v != "" {
		return v
	}
	return ClientIDValue()
}

// StartDeviceFlow 申请 device code 与用户验证码。
func (c *OAuthClient) StartDeviceFlow(ctx context.Context) (DeviceAuth, error) {
	id := c.clientID()
	if id == "" {
		return DeviceAuth{}, errors.New("未配置 GitHub OAuth Client ID：请在源码中设置 BundledClientID，或设置 " + ClientIDEnv)
	}
	form := url.Values{"client_id": {id}, "scope": {Scope}}
	var auth DeviceAuth
	if err := c.postForm(ctx, c.endpoint(c.DeviceCodeURL, DeviceCodeEndpoint), form, &auth); err != nil {
		return DeviceAuth{}, err
	}
	if auth.DeviceCode == "" || auth.UserCode == "" || auth.VerificationURI == "" {
		return DeviceAuth{}, errors.New("GitHub 返回的设备码信息不完整")
	}
	if auth.Interval <= 0 {
		auth.Interval = 5
	}
	if auth.ExpiresIn <= 0 {
		auth.ExpiresIn = 900
	}
	return auth, nil
}

// Exchange 用 device code 换取 access token。
// pending / slow_down 通过返回 ErrAuthorizationPending / ErrSlowDown 表达，
// 不视为网络错误；expired / denied 直接终止流程。
func (c *OAuthClient) Exchange(ctx context.Context, deviceCode string) (string, error) {
	form := url.Values{
		"client_id":   {c.clientID()},
		"device_code": {deviceCode},
		"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
	}
	var reply struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		Scope       string `json:"scope"`
		Error       string `json:"error"`
		ErrorDesc   string `json:"error_description"`
	}
	if err := c.postForm(ctx, c.endpoint(c.TokenURL, TokenEndpoint), form, &reply); err != nil {
		return "", err
	}
	switch reply.Error {
	case "":
		if reply.AccessToken == "" {
			return "", errors.New("GitHub 未返回 access token")
		}
		return reply.AccessToken, nil
	case "authorization_pending":
		return "", ErrAuthorizationPending
	case "slow_down":
		return "", ErrSlowDown
	case "expired_token":
		return "", ErrExpiredToken
	case "access_denied":
		return "", ErrAccessDenied
	default:
		return "", fmt.Errorf("GitHub 授权失败: %s %s", reply.Error, reply.ErrorDesc)
	}
}

// Login 查询 token 对应的 GitHub 登录名，用于设置页展示。
func (c *OAuthClient) Login(ctx context.Context, token string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint(c.UserURL, UserEndpoint), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("读取 GitHub 用户信息失败: HTTP %d", resp.StatusCode)
	}
	var user struct {
		Login string `json:"login"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&user); err != nil {
		return "", fmt.Errorf("解析 GitHub 用户信息失败: %w", err)
	}
	if user.Login == "" {
		return "", errors.New("GitHub 用户信息缺少 login")
	}
	return user.Login, nil
}

func (c *OAuthClient) endpoint(custom, fallback string) string {
	if strings.TrimSpace(custom) != "" {
		return custom
	}
	return fallback
}

func (c *OAuthClient) postForm(ctx context.Context, endpoint string, form url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("GitHub 请求失败: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("解析 GitHub 响应失败: %w", err)
	}
	return nil
}

// PollInterval 把 GitHub 的 interval（秒）转换为等待时长，并限制上下界。
func PollInterval(seconds int) time.Duration {
	if seconds <= 0 {
		seconds = 5
	}
	if seconds > 30 {
		seconds = 30
	}
	return time.Duration(seconds) * time.Second
}

// ParseExpiresIn 便于上层从设备码响应计算过期时间。
func ParseExpiresIn(seconds int) time.Time {
	if seconds <= 0 {
		seconds = 900
	}
	return time.Now().Add(time.Duration(seconds) * time.Second)
}

// FormatUserCode 把验证码按 GitHub 展示形式分组（XXXX-XXXX），便于阅读。
func FormatUserCode(code string) string {
	code = strings.TrimSpace(code)
	if len(code) == 8 && !strings.Contains(code, "-") {
		return code[:4] + "-" + code[4:]
	}
	return code
}
