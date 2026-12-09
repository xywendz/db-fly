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

// 设备码轮询与 token 刷新的几种非成功状态，上层据此决定等待、重试或终止。
var (
	ErrAuthorizationPending = errors.New("authorization_pending")
	ErrSlowDown             = errors.New("slow_down")
	ErrExpiredToken         = errors.New("expired_token")
	ErrAccessDenied         = errors.New("access_denied")
	// ErrBadRefreshToken 表示 refresh token 已失效，必须重新授权。
	ErrBadRefreshToken = errors.New("bad_refresh_token")
)

// ResponseError 是 GitHub OAuth 返回的结构化错误（哨兵之外的错误码）。
type ResponseError struct {
	Code        string
	Description string
}

func (e *ResponseError) Error() string {
	if e.Description != "" {
		return "GitHub 授权失败: " + e.Code + ": " + e.Description
	}
	return "GitHub 授权失败: " + e.Code
}

// DeviceAuth 是设备码授权的起始信息，展示给用户完成浏览器验证。
type DeviceAuth struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
}

// Token 是 GitHub token 端点返回的完整凭据。
type Token struct {
	AccessToken  string
	RefreshToken string
	TokenType    string
	Scope        string
	ExpiresAt    time.Time // 未返回 expires_in 时为零值，表示不会主动过期轮换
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

// tokenReply 覆盖设备码换取与 refresh_token 刷新两种响应的全部字段。
type tokenReply struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	TokenType        string `json:"token_type"`
	Scope            string `json:"scope"`
	ExpiresIn        int    `json:"expires_in"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

// ExchangeToken 用 device code 换取完整 token，包含 refresh token 与有效期。
// pending / slow_down 通过哨兵错误表达，不视为网络错误。
func (c *OAuthClient) ExchangeToken(ctx context.Context, deviceCode string) (Token, error) {
	form := url.Values{
		"client_id":   {c.clientID()},
		"device_code": {deviceCode},
		"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
	}
	reply, err := c.tokenRequest(ctx, form)
	if err != nil {
		return Token{}, err
	}
	if mapped := mapTokenError(reply.Error, reply.ErrorDescription); mapped != nil {
		return Token{}, mapped
	}
	tok := tokenFromReply(reply)
	if tok.AccessToken == "" {
		return Token{}, errors.New("GitHub 未返回 access token")
	}
	return tok, nil
}

// Exchange 是 ExchangeToken 的兼容包装，只返回 access token。
func (c *OAuthClient) Exchange(ctx context.Context, deviceCode string) (string, error) {
	tok, err := c.ExchangeToken(ctx, deviceCode)
	return tok.AccessToken, err
}

// Refresh 用 refresh token 换取新 token。GitHub 设备码流程的刷新只需要
// client_id，不需要 client_secret；刷新成功后旧 refresh token 立即失效。
func (c *OAuthClient) Refresh(ctx context.Context, refreshToken string) (Token, error) {
	if strings.TrimSpace(refreshToken) == "" {
		return Token{}, ErrBadRefreshToken
	}
	form := url.Values{
		"client_id":     {c.clientID()},
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
	}
	reply, err := c.tokenRequest(ctx, form)
	if err != nil {
		return Token{}, err
	}
	if mapped := mapTokenError(reply.Error, reply.ErrorDescription); mapped != nil {
		return Token{}, mapped
	}
	tok := tokenFromReply(reply)
	if tok.AccessToken == "" {
		return Token{}, errors.New("GitHub 未返回 access token")
	}
	return tok, nil
}

func tokenFromReply(reply tokenReply) Token {
	return Token{
		AccessToken:  reply.AccessToken,
		RefreshToken: reply.RefreshToken,
		TokenType:    reply.TokenType,
		Scope:        reply.Scope,
		ExpiresAt:    parseTokenExpiry(reply.ExpiresIn),
	}
}

func parseTokenExpiry(seconds int) time.Time {
	if seconds <= 0 {
		return time.Time{}
	}
	return time.Now().Add(time.Duration(seconds) * time.Second)
}

func mapTokenError(code, description string) error {
	switch code {
	case "":
		return nil
	case "authorization_pending":
		return ErrAuthorizationPending
	case "slow_down":
		return ErrSlowDown
	case "expired_token":
		return ErrExpiredToken
	case "access_denied":
		return ErrAccessDenied
	case "bad_refresh_token", "invalid_grant":
		return ErrBadRefreshToken
	default:
		return &ResponseError{Code: code, Description: description}
	}
}

// tokenRequest 读取 token 端点的完整响应；即使 HTTP 非 2xx 也先解析 JSON，
// 这样 GitHub 返回的结构化错误码能被准确映射为哨兵错误。
func (c *OAuthClient) tokenRequest(ctx context.Context, form url.Values) (tokenReply, error) {
	var reply tokenReply
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint(c.TokenURL, TokenEndpoint), strings.NewReader(form.Encode()))
	if err != nil {
		return reply, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return reply, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return reply, err
	}
	parseErr := json.Unmarshal(body, &reply)
	httpFailed := resp.StatusCode < 200 || resp.StatusCode >= 300
	if parseErr != nil || httpFailed {
		if mapped := mapTokenError(reply.Error, reply.ErrorDescription); mapped != nil {
			return reply, mapped
		}
		if parseErr != nil {
			return reply, fmt.Errorf("解析 GitHub token 响应失败: %w", parseErr)
		}
		return reply, fmt.Errorf("GitHub token 请求失败: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return reply, nil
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
