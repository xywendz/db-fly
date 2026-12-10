package selfupdate

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	githubAPIURL = "https://api.github.com"
	// The API asset endpoint normally succeeds quickly. Only when it fails do
	// we fall back to github.com, which can be slow on some networks; 15s was
	// enough to cut off legitimate large downloads.
	directFallbackTimeout = 10 * time.Minute
)

// githubAssetTransport 让发布资产走 API 端点下载。
//
// 背景：部分网络能访问 api.github.com，但 github.com/.../releases/download
// 会被阻断。provider 给出的下载地址两种都会出现（资产本体与 checksums.txt），
// 这里先通过 API 查到资产 id，再改用 /repos/{repo}/releases/assets/{id} 拉取。
// 该端点会 302 到同一个 release-assets 对象，字节与校验结果完全不变。
type githubAssetTransport struct {
	base    http.RoundTripper
	apiBase string
	repo    string

	mu         sync.Mutex
	ids        map[string]int64
	identities map[string]resumeIdentity
	lookup     *http.Client
	cache      *resumeCache
}

// assetIdentitySetter is implemented by the transport so the provider can
// publish the checked release's size and digest before the asset is fetched.
// Those values become part of the resume cache key and metadata.
type assetIdentitySetter interface {
	SetAssetIdentity(tag, name string, size int64, digest []byte)
}

func newGitHubAssetTransport(base http.RoundTripper, apiBase string, caches ...*resumeCache) *githubAssetTransport {
	if base == nil {
		base = http.DefaultTransport
	}
	apiBase = strings.TrimRight(apiBase, "/")
	if apiBase == "" {
		apiBase = githubAPIURL
	}
	cache := newResumeCache()
	if len(caches) > 0 && caches[0] != nil {
		cache = caches[0]
	}
	return &githubAssetTransport{
		base:       base,
		apiBase:    apiBase,
		repo:       repository,
		ids:        make(map[string]int64),
		identities: make(map[string]resumeIdentity),
		lookup:     &http.Client{Transport: base, Timeout: 15 * time.Second},
		cache:      cache,
	}
}

func (t *githubAssetTransport) SetAssetIdentity(tag, name string, size int64, digest []byte) {
	if tag == "" || name == "" {
		return
	}
	digestText := ""
	if len(digest) > 0 {
		digestText = hex.EncodeToString(digest)
	}
	t.mu.Lock()
	t.identities[tag+"\x00"+name] = resumeIdentity{Tag: tag, Asset: name, Size: size, Digest: digestText}
	t.mu.Unlock()
}

func (t *githubAssetTransport) identity(tag, name string) resumeIdentity {
	t.mu.Lock()
	defer t.mu.Unlock()
	if id, ok := t.identities[tag+"\x00"+name]; ok {
		return id
	}
	// Sidecars such as checksums.txt have no release metadata; their cache
	// key still carries tag and name with empty size/digest fields.
	return resumeIdentity{Tag: tag, Asset: name}
}

type assetFetch func(*http.Request) (*http.Response, error)

func (t *githubAssetTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	tag, name, ok := parseReleaseDownloadURL(req.URL, t.repo)
	if !ok || req.Method != http.MethodGet {
		return t.base.RoundTrip(req)
	}

	// Keep release assets resumable across retries and restarts. The key now
	// carries tag, asset name, expected size and the artifact's SHA-256 so
	// bytes from a re-published release are never stitched into this one.
	id := t.identity(tag, name)
	key := id.key(t.apiBase)
	fetch := func(r *http.Request) (*http.Response, error) {
		id, err := t.assetID(r.Context(), tag, name)
		if err == nil {
			out := r.Clone(r.Context())
			out.URL, err = url.Parse(fmt.Sprintf("%s/repos/%s/releases/assets/%d", t.apiBase, t.repo, id))
			if err == nil {
				out.Host = out.URL.Host
				out.Header.Set("Accept", "application/octet-stream")
				resp, roundTripErr := t.base.RoundTrip(out)
				if roundTripErr == nil && resp.StatusCode < 400 {
					return resp, nil
				}
				if resp != nil {
					_ = resp.Body.Close()
				}
				if roundTripErr != nil {
					err = roundTripErr
				} else {
					err = fmt.Errorf("API 资产下载返回 HTTP %d", resp.StatusCode)
				}
			}
		}
		log.Printf("selfupdate: 无法通过 API 定位 %s/%s，回退直连: %v", tag, name, err)
		return t.direct(r)
	}
	return t.roundTripCached(req, key, fetch, id)
}

// roundTripCached turns a plain GET into a Range request when a usable partial
// download exists, then presents the cached prefix plus the new bytes as one
// complete response. Any inconsistency restarts the download from zero.
func (t *githubAssetTransport) roundTripCached(req *http.Request, key string, fetch assetFetch, id resumeIdentity) (*http.Response, error) {
	if req.Header.Get("Range") != "" {
		return fetch(req)
	}

	offset, etag, lastModified, ok := t.cache.load(key)
	if !ok || offset <= 0 {
		return t.roundTripFresh(req, key, fetch, id)
	}

	resume := req.Clone(req.Context())
	resume.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	if etag != "" {
		resume.Header.Set("If-Range", etag)
	} else if lastModified != "" {
		resume.Header.Set("If-Range", lastModified)
	}

	resp, err := fetch(resume)
	if err != nil {
		// A transport failure keeps the partial file for the next attempt.
		return nil, err
	}
	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		_ = resp.Body.Close()
		t.cache.remove(key)
		return t.roundTripFresh(req, key, fetch, id)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp, nil
	}
	if resp.StatusCode != http.StatusPartialContent {
		// The server ignored Range (or If-Range rejected our validator):
		// use the fresh 200 body instead of stitching mismatched bytes.
		_ = resp.Body.Close()
		t.cache.remove(key)
		return t.roundTripFresh(req, key, fetch, id)
	}

	start, _, total, valid := parseContentRange(resp.Header.Get("Content-Range"))
	if !valid || start != offset {
		_ = resp.Body.Close()
		t.cache.remove(key)
		return t.roundTripFresh(req, key, fetch, id)
	}
	prefix, err := os.Open(t.cache.dataPath(key))
	if err != nil {
		_ = resp.Body.Close()
		t.cache.remove(key)
		return t.roundTripFresh(req, key, fetch, id)
	}
	appendFile, err := t.cache.continueAt(key)
	if err != nil {
		_ = prefix.Close()
		_ = resp.Body.Close()
		t.cache.remove(key)
		return t.roundTripFresh(req, key, fetch, id)
	}
	if total <= 0 && resp.ContentLength > 0 {
		total = offset + resp.ContentLength
	}
	return t.cache.wrapResponse(resp, key, prefix, appendFile, total), nil
}

func (t *githubAssetTransport) roundTripFresh(req *http.Request, key string, fetch assetFetch, id resumeIdentity) (*http.Response, error) {
	resp, err := fetch(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp, nil
	}
	return t.cache.wrapFresh(resp, key, id), nil
}

// direct 在 API 资产端点不可用时直连 github.com，并保留一个较长但有界的
// 超时：既能下载大文件，也不会让被阻断的网络无限期卡住更新流程。
func (t *githubAssetTransport) direct(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithTimeout(req.Context(), directFallbackTimeout)
	resp, err := t.base.RoundTrip(req.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &cancelReadCloser{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

func (t *githubAssetTransport) assetID(ctx context.Context, tag, name string) (int64, error) {
	key := tag + "\x00" + name
	t.mu.Lock()
	defer t.mu.Unlock()
	if id, ok := t.ids[key]; ok {
		return id, nil
	}

	endpoint := fmt.Sprintf("%s/repos/%s/releases/tags/%s", t.apiBase, t.repo, url.PathEscape(tag))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := t.lookup.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("GitHub API 查询 release %s 返回 HTTP %d", tag, resp.StatusCode)
	}

	var payload struct {
		Assets []struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return 0, err
	}
	for _, asset := range payload.Assets {
		if asset.Name == name {
			t.ids[key] = asset.ID
			return asset.ID, nil
		}
	}
	return 0, fmt.Errorf("release %s 中没有资产 %s", tag, name)
}

func parseReleaseDownloadURL(u *url.URL, repo string) (tag, name string, ok bool) {
	if u == nil || !strings.EqualFold(u.Host, "github.com") {
		return "", "", false
	}
	prefix := "/" + repo + "/releases/download/"
	if !strings.HasPrefix(u.Path, prefix) {
		return "", "", false
	}
	parts := strings.SplitN(strings.TrimPrefix(u.Path, prefix), "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

type cancelReadCloser struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelReadCloser) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}
