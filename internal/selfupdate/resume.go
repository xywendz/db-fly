package selfupdate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// resumeCache keeps partially downloaded release assets across retries and
// application restarts. The updater itself creates a brand-new staging file
// on every attempt, so without this cache a dropped connection always means
// downloading the whole archive again.
//
// Cache files are best-effort: any unreadable/inconsistent entry is discarded
// and the update falls back to a normal full download. The updater's checksum
// verification remains the final authority over the bytes.
type resumeCache struct {
	dir string
}

const (
	// resumeCacheTTL bounds how long an interrupted download stays reusable.
	// Older entries are pruned during Init, before any update can start.
	resumeCacheTTL = 7 * 24 * time.Hour
	resumeMetaExt  = ".json"
	resumeDataExt  = ".part"
)

// resumeMeta describes one cached partial download. Size and Digest identify
// the complete artifact the prefix belongs to; they are stored alongside the
// HTTP validators so a stale or mismatched entry can be discarded before it
// is ever stitched into a response.
type resumeMeta struct {
	Key          string    `json:"key"`
	ETag         string    `json:"etag,omitempty"`
	LastModified string    `json:"last_modified,omitempty"`
	Size         int64     `json:"size,omitempty"`
	Digest       string    `json:"digest,omitempty"` // hex-encoded SHA-256 of the complete asset
	UpdatedAt    time.Time `json:"updated_at"`
}

// resumeIdentity is the release-level identity of a cached asset. The cache
// key hashes all four fields, so a re-published tag with a different asset
// size or digest can never reuse bytes from the old release.
type resumeIdentity struct {
	Tag    string
	Asset  string
	Size   int64
	Digest string
}

func (id resumeIdentity) key(base string) string {
	return strings.Join([]string{
		base,
		id.Tag,
		id.Asset,
		strconv.FormatInt(id.Size, 10),
		id.Digest,
	}, "\x00")
}

func isHexSHA256(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func newResumeCache() *resumeCache {
	base, err := os.UserCacheDir()
	if err != nil || base == "" {
		base = os.TempDir()
	}
	return &resumeCache{dir: filepath.Join(base, "db-fly", "updates")}
}

func (c *resumeCache) paths(key string) (data, meta string) {
	sum := sha256.Sum256([]byte(key))
	name := hex.EncodeToString(sum[:])
	return filepath.Join(c.dir, name+resumeDataExt), filepath.Join(c.dir, name+resumeMetaExt)
}

func (c *resumeCache) dataPath(key string) string {
	data, _ := c.paths(key)
	return data
}

// load returns the cached byte count only when both the partial data and its
// matching metadata are present. Metadata includes the original validators so
// a stale entry can be revalidated with If-Range.
func (c *resumeCache) load(key string) (offset int64, etag, lastModified string, ok bool) {
	if c == nil || c.dir == "" {
		return 0, "", "", false
	}
	dataPath, metaPath := c.paths(key)
	st, err := os.Stat(dataPath)
	if err != nil || st.Size() <= 0 {
		return 0, "", "", false
	}
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		c.remove(key)
		return 0, "", "", false
	}
	var meta resumeMeta
	if err := json.Unmarshal(raw, &meta); err != nil || meta.Key != key {
		c.remove(key)
		return 0, "", "", false
	}
	// A cached prefix is only trustworthy while its validators are fresh and
	// consistent with the artifact identity recorded when it was created.
	now := time.Now()
	if meta.UpdatedAt.IsZero() || now.Sub(meta.UpdatedAt) > resumeCacheTTL || meta.UpdatedAt.After(now.Add(time.Hour)) {
		c.remove(key)
		return 0, "", "", false
	}
	if meta.Digest != "" && !isHexSHA256(meta.Digest) {
		c.remove(key)
		return 0, "", "", false
	}
	if meta.Size > 0 && st.Size() >= meta.Size {
		// A full-sized leftover was never committed by the updater; resuming
		// it would only produce a 416, so start over instead.
		c.remove(key)
		return 0, "", "", false
	}
	return st.Size(), meta.ETag, meta.LastModified, true
}

// writeMeta replaces the metadata file atomically. A crash while writing can
// leave a .tmp file, which prune removes on the next Init.
func (c *resumeCache) writeMeta(metaPath string, meta resumeMeta) error {
	raw, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	tmp := metaPath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, metaPath)
}

// prune removes expired metadata, its partial data, orphaned partials and
// interrupted metadata writes. It runs before any update flow starts.
func (c *resumeCache) prune(maxAge time.Duration) {
	if c == nil || c.dir == "" {
		return
	}
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return
	}
	now := time.Now()
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasSuffix(name, resumeMetaExt+".tmp") {
			_ = os.Remove(filepath.Join(c.dir, name))
			continue
		}
		if !strings.HasSuffix(name, resumeMetaExt) {
			continue
		}
		metaPath := filepath.Join(c.dir, name)
		raw, readErr := os.ReadFile(metaPath)
		var meta resumeMeta
		expired := readErr != nil || json.Unmarshal(raw, &meta) != nil || meta.Key == "" ||
			meta.UpdatedAt.IsZero() || now.Sub(meta.UpdatedAt) > maxAge ||
			meta.UpdatedAt.After(now.Add(time.Hour))
		if expired {
			_ = os.Remove(metaPath)
			_ = os.Remove(strings.TrimSuffix(metaPath, resumeMetaExt) + resumeDataExt)
		}
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, resumeDataExt) {
			continue
		}
		metaPath := filepath.Join(c.dir, strings.TrimSuffix(name, resumeDataExt)+resumeMetaExt)
		if _, err := os.Stat(metaPath); err != nil {
			_ = os.Remove(filepath.Join(c.dir, name))
		}
	}
}

// begin creates a fresh partial entry and returns an append-only writer for
// the bytes as they are delivered to the updater.
func (c *resumeCache) begin(key, etag, lastModified string, size int64, digest string) (*os.File, error) {
	if c == nil || c.dir == "" {
		return nil, os.ErrInvalid
	}
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return nil, err
	}
	dataPath, metaPath := c.paths(key)
	// Truncate data first, then publish matching metadata atomically: a crash
	// can then only leave a partial file without metadata, which prune drops.
	appendFile, err := os.OpenFile(dataPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	meta := resumeMeta{
		Key:          key,
		ETag:         etag,
		LastModified: lastModified,
		Size:         size,
		Digest:       digest,
		UpdatedAt:    time.Now(),
	}
	if err := c.writeMeta(metaPath, meta); err != nil {
		_ = appendFile.Close()
		return nil, err
	}
	return appendFile, nil
}

// continueAt opens the existing partial entry for appending after a 206.
func (c *resumeCache) continueAt(key string) (*os.File, error) {
	if c == nil || c.dir == "" {
		return nil, os.ErrInvalid
	}
	dataPath, _ := c.paths(key)
	return os.OpenFile(dataPath, os.O_WRONLY|os.O_APPEND, 0o600)
}

func (c *resumeCache) remove(key string) {
	if c == nil || c.dir == "" {
		return
	}
	dataPath, metaPath := c.paths(key)
	_ = os.Remove(dataPath)
	_ = os.Remove(metaPath)
}

// wrapResponse exposes a response to the caller as a complete byte stream
// while recording whatever the caller actually reads. If the stream finishes,
// the cache is removed; if it is interrupted, the bytes already read stay on
// disk for the next attempt.
func (c *resumeCache) wrapResponse(resp *http.Response, key string, prefix *os.File, appendFile *os.File, expected int64) *http.Response {
	body := &resumeBody{
		source:     resp.Body,
		prefix:     prefix,
		appendFile: appendFile,
		cache:      c,
		key:        key,
		expected:   expected,
	}
	resp.Body = body
	if expected > 0 {
		resp.ContentLength = expected
		resp.Header.Set("Content-Length", strconv.FormatInt(expected, 10))
	}
	resp.Header.Del("Content-Range")
	resp.StatusCode = http.StatusOK
	resp.Status = "200 OK"
	return resp
}

func (c *resumeCache) wrapFresh(resp *http.Response, key string, id resumeIdentity) *http.Response {
	appendFile, err := c.begin(key, resp.Header.Get("ETag"), resp.Header.Get("Last-Modified"), id.Size, id.Digest)
	if err != nil {
		log.Printf("selfupdate: 更新缓存不可用，本次不做续传: %v", err)
		return resp
	}
	return c.wrapResponse(resp, key, nil, appendFile, resp.ContentLength)
}

type resumeBody struct {
	source     io.ReadCloser
	prefix     *os.File
	appendFile *os.File
	cache      *resumeCache
	key        string
	expected   int64

	read     int64
	finished bool
}

func (b *resumeBody) Read(p []byte) (int, error) {
	for len(p) > 0 {
		if b.prefix != nil {
			n, err := b.prefix.Read(p)
			if n > 0 {
				b.read += int64(n)
				b.finishIfComplete()
				if err == io.EOF {
					// The cached prefix ended; the remaining bytes come from
					// the network response in the next Read call.
					if b.prefix != nil {
						_ = b.prefix.Close()
						b.prefix = nil
					}
					err = nil
				}
				return n, err
			}
			if err != nil {
				_ = b.prefix.Close()
				b.prefix = nil
				if err != io.EOF {
					return 0, err
				}
				continue
			}
			// A zero-byte read with no error should not spin forever.
			_ = b.prefix.Close()
			b.prefix = nil
			continue
		}

		n, err := b.source.Read(p)
		if n > 0 {
			if b.appendFile != nil {
				if _, werr := b.appendFile.Write(p[:n]); werr != nil {
					return n, werr
				}
			}
			b.read += int64(n)
		}
		if err == io.EOF {
			// A normal end of stream means the download is complete even when
			// the server did not send Content-Length.
			b.finish()
		} else {
			b.finishIfComplete()
		}
		return n, err
	}
	return 0, nil
}

func (b *resumeBody) finishIfComplete() {
	if b.expected > 0 && b.read >= b.expected {
		b.finish()
	}
}

func (b *resumeBody) finish() {
	if b.finished {
		return
	}
	b.finished = true
	// Close before removing: Windows cannot delete an open file.
	if b.prefix != nil {
		_ = b.prefix.Close()
		b.prefix = nil
	}
	if b.appendFile != nil {
		_ = b.appendFile.Close()
		b.appendFile = nil
	}
	if b.cache != nil {
		b.cache.remove(b.key)
	}
}

func (b *resumeBody) Close() error {
	err := b.source.Close()
	if b.prefix != nil {
		_ = b.prefix.Close()
		b.prefix = nil
	}
	if b.appendFile != nil {
		_ = b.appendFile.Close()
		b.appendFile = nil
	}
	if !b.finished && b.read > 0 && b.cache != nil {
		// Keep the partial bytes, but refresh the metadata timestamp so a
		// later attempt knows it is dealing with a recent interrupted read.
		_, metaPath := b.cache.paths(b.key)
		raw, readErr := os.ReadFile(metaPath)
		var meta resumeMeta
		if readErr == nil && json.Unmarshal(raw, &meta) == nil && meta.Key == b.key {
			meta.UpdatedAt = time.Now()
			_ = b.cache.writeMeta(metaPath, meta)
		}
	}
	return err
}

// parseContentRange accepts "bytes 3-5/6" and "bytes 3-5/*".
func parseContentRange(value string) (start, end, total int64, ok bool) {
	value = strings.TrimSpace(value)
	if !strings.HasPrefix(strings.ToLower(value), "bytes ") {
		return 0, 0, 0, false
	}
	rangePart, totalPart, found := strings.Cut(strings.TrimPrefix(value, "bytes "), "/")
	if !found {
		return 0, 0, 0, false
	}
	rangePart = strings.TrimSpace(rangePart)
	startText, endText, found := strings.Cut(rangePart, "-")
	if !found {
		return 0, 0, 0, false
	}
	start, err := strconv.ParseInt(strings.TrimSpace(startText), 10, 64)
	if err != nil || start < 0 {
		return 0, 0, 0, false
	}
	end, err = strconv.ParseInt(strings.TrimSpace(endText), 10, 64)
	if err != nil || end < start {
		return 0, 0, 0, false
	}
	if strings.TrimSpace(totalPart) == "*" {
		return start, end, 0, true
	}
	total, err = strconv.ParseInt(strings.TrimSpace(totalPart), 10, 64)
	if err != nil || total <= end {
		return 0, 0, 0, false
	}
	return start, end, total, true
}
