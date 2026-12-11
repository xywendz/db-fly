package selfupdate

import (
	"context"
	"io"

	"github.com/wailsapp/wails/v3/pkg/updater"
)

// fastProvider wraps the GitHub provider with a header-only 302 probe on
// /releases/latest. When the probe proves the app is already up to date,
// Check returns (nil, nil) without touching the API or downloading the
// checksum sidecar. Both background and manual checks go through this path,
// so a TLS timeout on api.github.com no longer breaks "already up to date".
type fastProvider struct {
	inner      updater.Provider
	latestURL  string
	identities assetIdentitySetter
}

func newFastProvider(inner updater.Provider, identities ...assetIdentitySetter) updater.Provider {
	p := &fastProvider{inner: inner, latestURL: releaseLatestURL}
	if len(identities) > 0 {
		p.identities = identities[0]
	}
	return p
}

func (p *fastProvider) Name() string { return p.inner.Name() }

func (p *fastProvider) Check(ctx context.Context, req updater.CheckRequest) (*updater.Release, error) {
	if tag := probeLatestTag(ctx, p.latestURL); tag != "" && probeSaysUpToDate(tag, req.CurrentVersion) {
		return nil, nil
	}
	rel, err := p.inner.Check(ctx, req)
	if err == nil && rel != nil && p.identities != nil {
		tag, _ := rel.Metadata["github.release.tag"].(string)
		var digest []byte
		if rel.Verification != nil {
			digest = rel.Verification.Digest
		}
		p.identities.SetAssetIdentity(tag, rel.Artifact.Filename, rel.Artifact.Size, digest)
	}
	return rel, err
}

// Download forwards to the wrapped provider while mirroring its progress
// callback into the update panel. The updater's own progress tracking only
// reaches the event bus as a framework event; the panel needs the same numbers
// on the selfupdate status channel, so they are tapped here.
func (p *fastProvider) Download(ctx context.Context, r *updater.Release, dst io.Writer, onProgress func(written, total int64)) error {
	if onProgress == nil {
		onProgress = func(int64, int64) {}
	}
	return p.inner.Download(ctx, r, dst, func(written, total int64) {
		onProgress(written, total)
		notifyDownloadProgress(written, total)
	})
}
