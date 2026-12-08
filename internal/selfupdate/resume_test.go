package selfupdate

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseContentRange(t *testing.T) {
	tests := []struct {
		value string
		start int64
		total int64
		valid bool
	}{
		{"bytes 3-5/6", 3, 6, true},
		{" bytes 0-99/100 ", 0, 100, true},
		{"bytes 3-5/*", 3, 0, true},
		{"bytes 3-5/5", 0, 0, false},
		{"bytes 5-3/6", 0, 0, false},
		{"none", 0, 0, false},
	}
	for _, tt := range tests {
		start, _, total, ok := parseContentRange(tt.value)
		if ok != tt.valid || (ok && (start != tt.start || total != tt.total)) {
			t.Errorf("parseContentRange(%q) = (%d, %d, %v), want (%d, %d, %v)",
				tt.value, start, total, ok, tt.start, tt.total, tt.valid)
		}
	}
}

func TestRoundTripCachedResumesPartialDownload(t *testing.T) {
	cache := &resumeCache{dir: t.TempDir()}
	transport := &githubAssetTransport{cache: cache}
	req := httptest.NewRequest(http.MethodGet, "https://example.test/asset.zip", nil)
	key := "release/asset.zip"

	calls := 0
	fetch := func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return &http.Response{
				StatusCode:    http.StatusOK,
				Header:        http.Header{"Etag": {"v1"}},
				Body:          io.NopCloser(strings.NewReader("abcdef")),
				ContentLength: 6,
			}, nil
		}
		if got := r.Header.Get("Range"); got != "bytes=3-" {
			t.Fatalf("resume request Range = %q, want bytes=3-", got)
		}
		if got := r.Header.Get("If-Range"); got != "v1" {
			t.Fatalf("resume request If-Range = %q, want v1", got)
		}
		return &http.Response{
			StatusCode:    http.StatusPartialContent,
			Header:        http.Header{"Content-Range": {"bytes 3-5/6"}},
			Body:          io.NopCloser(strings.NewReader("def")),
			ContentLength: 3,
		}, nil
	}

	first, err := transport.roundTripCached(req, key, fetch)
	if err != nil {
		t.Fatal(err)
	}
	head := make([]byte, 3)
	if _, err := io.ReadFull(first.Body, head); err != nil {
		t.Fatal(err)
	}
	if err := first.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if string(head) != "abc" {
		t.Fatalf("first read = %q, want abc", head)
	}
	st, err := os.Stat(cache.dataPath(key))
	if err != nil || st.Size() != 3 {
		t.Fatalf("partial cache size = %v, %v; want 3", st, err)
	}

	second, err := transport.roundTripCached(req, key, fetch)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(second.Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if string(got) != "abcdef" {
		t.Fatalf("resumed body = %q, want abcdef", got)
	}
	if calls != 2 {
		t.Fatalf("fetch calls = %d, want 2", calls)
	}
	if _, err := os.Stat(cache.dataPath(key)); !os.IsNotExist(err) {
		t.Fatalf("cache should be removed after a complete read, stat err = %v", err)
	}
}

func TestRoundTripCachedRangeIgnoredRestarts(t *testing.T) {
	cache := &resumeCache{dir: t.TempDir()}
	transport := &githubAssetTransport{cache: cache}
	req := httptest.NewRequest(http.MethodGet, "https://example.test/asset.zip", nil)
	key := "release/asset-ignored.zip"

	calls := 0
	fetch := func(r *http.Request) (*http.Response, error) {
		calls++
		body := "abcdef"
		status := http.StatusOK
		if calls == 2 {
			if r.Header.Get("Range") == "" {
				t.Fatal("second call should carry Range")
			}
			// Simulate a server/proxy that ignores Range.
		} else if calls == 3 {
			if r.Header.Get("Range") != "" {
				t.Fatal("restart call should not carry Range")
			}
		}
		return &http.Response{
			StatusCode:    status,
			Header:        http.Header{},
			Body:          io.NopCloser(strings.NewReader(body)),
			ContentLength: int64(len(body)),
		}, nil
	}

	first, err := transport.roundTripCached(req, key, fetch)
	if err != nil {
		t.Fatal(err)
	}
	head := make([]byte, 3)
	if _, err := io.ReadFull(first.Body, head); err != nil {
		t.Fatal(err)
	}
	_ = first.Body.Close()

	second, err := transport.roundTripCached(req, key, fetch)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(second.Body)
	if err != nil {
		t.Fatal(err)
	}
	_ = second.Body.Close()
	if string(got) != "abcdef" {
		t.Fatalf("body after ignored Range = %q, want abcdef", got)
	}
	if calls != 3 {
		t.Fatalf("fetch calls = %d, want 3", calls)
	}
}

type rewriteTransport struct {
	target *url.URL
}

func (r rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	out.URL.Scheme = r.target.Scheme
	out.URL.Host = r.target.Host
	out.Host = ""
	return http.DefaultTransport.RoundTrip(out)
}

func TestGitHubAssetTransportRoundTripResumes(t *testing.T) {
	asset := []byte("abcdef")
	var rangeRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/xywendz/db-fly/releases/tags/v1":
			_, _ = w.Write([]byte(`{"assets":[{"id":7,"name":"asset.zip"}]}`))
		case "/repos/xywendz/db-fly/releases/assets/7":
			rangeHeader := r.Header.Get("Range")
			if rangeHeader == "" {
				w.Header().Set("Content-Length", strconv.Itoa(len(asset)))
				_, _ = w.Write(asset)
				return
			}
			rangeRequests.Add(1)
			offsetText, _, found := strings.Cut(strings.TrimPrefix(rangeHeader, "bytes="), "-")
			offset, err := strconv.Atoi(offsetText)
			if !found {
				err = fmt.Errorf("missing range end")
			}
			if err != nil || offset < 0 || offset > len(asset) {
				t.Errorf("unexpected Range %q", rangeHeader)
				return
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, len(asset)-1, len(asset)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(asset[offset:])
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := newGitHubAssetTransport(rewriteTransport{target: target}, server.URL)
	cache := &resumeCache{dir: t.TempDir()}
	transport.cache = cache
	req := httptest.NewRequest(http.MethodGet,
		"https://github.com/xywendz/db-fly/releases/download/v1/asset.zip", nil)
	key := server.URL + "\x00v1\x00asset.zip"

	first, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	head := make([]byte, 3)
	if _, err := io.ReadFull(first.Body, head); err != nil {
		t.Fatal(err)
	}
	_ = first.Body.Close()

	second, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(second.Body)
	if err != nil {
		t.Fatal(err)
	}
	_ = second.Body.Close()
	if string(got) != string(asset) {
		t.Fatalf("resumed body = %q, want %q", got, asset)
	}
	if rangeRequests.Load() != 1 {
		t.Fatalf("range requests = %d, want 1", rangeRequests.Load())
	}
	if _, err := os.Stat(cache.dataPath(key)); !os.IsNotExist(err) {
		t.Fatalf("cache should be removed after a complete read, stat err = %v", err)
	}
}

func TestUpdateTimeoutsAllowLargeDownloads(t *testing.T) {
	if directFallbackTimeout < 5*time.Minute {
		t.Errorf("directFallbackTimeout = %v, too short for a release asset", directFallbackTimeout)
	}
	if httpTimeout < 30*time.Minute {
		t.Errorf("httpTimeout = %v, too short for a slow full download", httpTimeout)
	}
	if checkTimeout <= httpTimeout {
		t.Errorf("checkTimeout = %v must outlast httpTimeout = %v", checkTimeout, httpTimeout)
	}
}
