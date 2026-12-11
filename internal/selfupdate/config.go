// Package selfupdate wires the Wails v3 updater to the project's GitHub
// Releases. It only configures the updater; Wails owns download, digest
// verification, binary swap and restart. The UI is driven entirely by events
// (see flow.go) so no separate updater window is ever opened.
package selfupdate

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/wailsapp/wails/v3/pkg/updater"
	"github.com/wailsapp/wails/v3/pkg/updater/providers/github"
)

const (
	// CheckEvent is emitted by the frontend to trigger a manual update check.
	CheckEvent = "db-fly:check-updates"

	// Keep in sync with the git remote (`git remote get-url origin`). The
	// GitHub provider treats a 404 from /releases/latest as "up to date", so a
	// wrong owner silently disables every update check.
	repository    = "xywendz/db-fly"
	checksumAsset = "checksums.txt"
	// Repository 供「关于」页展示与打开项目主页，避免前端硬编码仓库地址。
	Repository = "https://github.com/" + repository

	checkInterval = 6 * time.Hour
	// 更新包体积可能达到数十 MB；外层 ctx 必须比 HTTP 客户端超时更长，
	// 否则慢网络下刚下载就会被外层取消，续传也无从谈起。
	checkTimeout  = 35 * time.Minute
	helperTimeout = 45 * time.Second
	initialDelay  = 10 * time.Second
	httpTimeout   = 30 * time.Minute
	expectedOS    = "windows"
	expectedArch  = "amd64"
	assetNameBase = "db-fly-gui"
)

// gitDescribe matches `git describe --tags` output such as v1.2.3-4-gdeadbee.
// SemVer treats "-4-gdeadbee" as a pre-release, which would make the release
// tag v1.2.3 look newer than a build four commits after it. Move the distance
// into build metadata so such builds compare equal to their base tag.
var gitDescribe = regexp.MustCompile(`^([vV]?\d+\.\d+\.\d+)-(\d+)-(g[0-9a-fA-F]+)$`)

// currentVersion 是本次运行的可执行文件版本（已规范化），用于更新面板
// 展示「当前版本 → 新版本」。
var currentVersion string

// Init configures app.Updater once. An error means automatic updates are
// unavailable for this session; the application itself still starts normally.
// Release assets are routed through the GitHub API asset endpoint because the
// github.com download host is unreachable on some networks; the bytes and the
// checksum verification stay the same.
func Init(u *updater.Updater, version string) error {
	if u == nil {
		return fmt.Errorf("selfupdate: updater is nil")
	}
	// Drop stale partial releases before anything can be downloaded. The
	// transport shares this cache so it can publish the checked asset's size
	// and digest into the cache key and metadata.
	cache := newResumeCache()
	cache.prune(resumeCacheTTL)
	transport := newGitHubAssetTransport(http.DefaultTransport, githubAPIURL, cache)
	provider, err := github.New(github.Config{
		Repository:    repository,
		ChecksumAsset: checksumAsset,
		AssetMatcher:  matchAsset,
		HTTPClient: &http.Client{
			Transport: transport,
			Timeout:   httpTimeout,
		},
	})
	if err != nil {
		return fmt.Errorf("selfupdate: configure GitHub provider: %w", err)
	}
	currentVersion = normalizeVersion(version)
	return u.Init(updater.Config{
		CurrentVersion:     currentVersion,
		Providers:          []updater.Provider{newFastProvider(provider, transport)},
		HelperReadyTimeout: helperTimeout,
		// 不使用 Wails 的内置更新窗口：进度统一由主窗口底部面板展示。
		// 注意零值（nil）会回落到内置窗口，必须显式指定 WindowNone。
		Window: updater.WindowNone,
	})
}

// StartBackgroundChecks checks shortly after startup and then every
// checkInterval. Background checks only report that a newer release exists;
// they never download or restart on their own.
func StartBackgroundChecks(ctx context.Context, u *updater.Updater) {
	go func() {
		timer := time.NewTimer(initialDelay)
		defer timer.Stop()
		select {
		case <-timer.C:
			if err := checkQuiet(ctx, u); err != nil {
				log.Printf("自动检查更新失败: %v", err)
			}
		case <-ctx.Done():
			return
		}

		ticker := time.NewTicker(checkInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if err := checkQuiet(ctx, u); err != nil {
					log.Printf("自动检查更新失败: %v", err)
				}
			case <-ctx.Done():
				return
			}
		}
	}()
}

func normalizeVersion(version string) string {
	v := strings.TrimSpace(version)
	if v == "" {
		// 空版本会被 updater 的配置校验拒绝，导致自动更新静默失效。
		return "dev"
	}
	if m := gitDescribe.FindStringSubmatch(v); m != nil {
		return m[1] + "+" + m[2] + "." + m[3]
	}
	return v
}

// matchAsset selects the single-file Windows artifact published by the release
// workflow. A plain .gz is intentionally ignored: Wails unpacks .zip and
// .tar.gz, not a gzip-compressed bare executable.
func matchAsset(req updater.CheckRequest, assets []github.ReleaseAsset) int {
	if !strings.EqualFold(req.Platform, expectedOS) {
		return -1
	}
	arch := strings.ToLower(req.Arch)
	if arch == "" {
		arch = expectedArch
	}
	if arch != expectedArch {
		return -1
	}
	candidates := []string{
		fmt.Sprintf("%s-%s-%s.zip", assetNameBase, req.Platform, arch),
		fmt.Sprintf("%s-%s-%s.exe", assetNameBase, req.Platform, arch),
		assetNameBase + ".zip",
		assetNameBase + ".exe",
	}
	for _, name := range candidates {
		for i, asset := range assets {
			if strings.EqualFold(asset.Name, name) {
				return i
			}
		}
	}
	return -1
}
