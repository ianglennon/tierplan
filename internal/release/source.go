// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"github.com/regclient/regclient"
	"github.com/regclient/regclient/scheme"
	"github.com/regclient/regclient/scheme/reg"
	"github.com/regclient/regclient/types/descriptor"
	"github.com/regclient/regclient/types/errs"
	"github.com/regclient/regclient/types/manifest"
	"github.com/regclient/regclient/types/ref"
)

// Source is where the check reads releases from. A repository is named with its host
// (ghcr.io/ianglennon/tierplan).
type Source interface {
	// Tags are the tags of repository, in no particular order.
	Tags(ctx context.Context, repository string) ([]string, error)
	// Digest is the digest (sha256:...) of what repository's tag points at, or ErrNoTag.
	Digest(ctx context.Context, repository, tag string) (string, error)
	// Bundles are the sigstore bundles attached to repository's image digest. No bundle is no
	// error: the image is then not signed.
	Bundles(ctx context.Context, repository, digest string) ([][]byte, error)
}

// ErrNoTag says that a repository has no such tag.
var ErrNoTag = errors.New("no such tag")

const (
	// The largest manifest that is sent (the check sends none) and that is read.
	manifestPushMax = 1 << 20
	manifestPullMax = 8 << 20
	// tagLimit is how many tags of a repository are read at most. There are some twenty a
	// release, the signature tags included.
	tagLimit = 10_000
	// maxReferrers is how many referrers of an image are read at most. A release has two.
	maxReferrers = 10
	// bundleMediaType is the media type of the layer of a referrer that holds a sigstore bundle.
	// The referrer is told by it and by nothing else: the list ghcr.io answers with names a
	// useless artifact type (D-41).
	bundleMediaType = "application/vnd.dev.sigstore.bundle.v0.3+json"
)

// ghcr reads releases from the registry, anonymously: it is given no credential file and none of
// the registry credentials TierPlan stores, a ghcr.io one included (D-07).
type ghcr struct {
	rc  *regclient.RegClient
	log *slog.Logger
}

// newGHCR makes a source for one round, whose every request ends with ctx. It is not kept: regclient
// remembers per host what failed and waits longer each time, which a later round must not inherit.
func newGHCR(ctx context.Context, client *http.Client, userAgent string, log *slog.Logger) ghcr {
	bound := *client
	bound.Transport = boundTransport{ctx: ctx, next: client.Transport}
	return ghcr{log: log, rc: regclient.New(
		regclient.WithRegOpts(
			reg.WithHTTPClient(&bound),
			// One retry, which the sign-in of a repository takes: 0 is ignored by regclient.
			reg.WithRetryLimit(1),
			reg.WithManifestMax(manifestPushMax, manifestPullMax),
		),
		regclient.WithUserAgent(userAgent),
		// What regclient logs holds request and response headers.
		regclient.WithSlog(slog.New(slog.DiscardHandler)),
	)}
}

// boundTransport ends each request with ctx, beside the context it came with: regclient asks for its
// token with none, so that only the client's time limit would end that request (D-20). What it hands on
// is next's to judge, each hop of a redirect included.
type boundTransport struct {
	ctx  context.Context
	next http.RoundTripper
}

// RoundTrip is http.RoundTripper's. What watches ctx is let go of once the answer has been read to its
// end or closed.
func (b boundTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(req.Context())
	stop := context.AfterFunc(b.ctx, func() { cancel(context.Cause(b.ctx)) })
	release := func() {
		stop()
		cancel(nil)
	}
	res, err := b.next.RoundTrip(req.WithContext(ctx))
	if err != nil {
		release()
		return nil, err
	}
	if res.Body == nil || res.Body == http.NoBody { // there is nothing to read or to close
		release()
		return res, nil
	}
	res.Body = releasingBody{ReadCloser: res.Body, release: release}
	return res, nil
}

// releasingBody calls release, which may be called more than once, when nothing more is read of it.
type releasingBody struct {
	io.ReadCloser
	release func()
}

func (b releasingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.release()
	}
	return n, err
}

func (b releasingBody) Close() error {
	defer b.release()
	return b.ReadCloser.Close()
}

func (g ghcr) Tags(ctx context.Context, repository string) ([]string, error) {
	r, err := ref.New(repository)
	if err != nil {
		return nil, fmt.Errorf("the repository %s: %w", repository, err)
	}
	list, err := g.rc.TagList(ctx, r, scheme.WithTagLimit(tagLimit))
	if err != nil {
		return nil, fmt.Errorf("list the tags of %s: %w", repository, err)
	}
	tags, err := list.GetTags()
	if err != nil {
		return nil, fmt.Errorf("read the tags of %s: %w", repository, err)
	}
	return tags, nil
}

func (g ghcr) Digest(ctx context.Context, repository, tag string) (string, error) {
	r, err := ref.New(repository)
	if err != nil {
		return "", fmt.Errorf("the repository %s: %w", repository, err)
	}
	m, err := g.rc.ManifestHead(ctx, r.SetTag(tag))
	switch {
	case errors.Is(err, errs.ErrNotFound):
		return "", fmt.Errorf("%w: %s:%s", ErrNoTag, repository, tag)
	case err != nil:
		return "", fmt.Errorf("resolve %s:%s: %w", repository, tag, err)
	}
	digest := m.GetDescriptor().Digest.String()
	if digest == "" {
		return "", fmt.Errorf("resolve %s:%s: the registry named no digest", repository, tag)
	}
	return digest, nil
}

// Bundles walks from the image to its referrers and from each referrer to its bundle. ghcr.io has
// no referrers API, so regclient reads the list from the tag sha256-<hex> of the image. That tag can
// still name a referrer that has been deleted. One that is not there, or whose bundle is not, is passed
// over, as another may hold a valid signature; any other error ends the walk, since nothing is known then.
func (g ghcr) Bundles(ctx context.Context, repository, digest string) ([][]byte, error) {
	r, err := ref.New(repository)
	if err != nil {
		return nil, fmt.Errorf("the repository %s: %w", repository, err)
	}
	r = r.SetDigest(digest)
	list, err := g.rc.ReferrerList(ctx, r)
	if err != nil {
		return nil, fmt.Errorf("list the referrers of %s@%s: %w", repository, digest, err)
	}
	referrers := list.Descriptors
	if len(referrers) > maxReferrers {
		g.log.Warn("release check: an image has more referrers than are read, so a signature among the rest is not seen",
			"repository", repository, "digest", digest, "referrers", len(referrers), "read", maxReferrers)
		referrers = referrers[:maxReferrers]
	}
	gone := func(err error) bool {
		if !errors.Is(err, errs.ErrNotFound) {
			return false
		}
		g.log.Warn("release check: a referrer of an image is not there, so a signature it may have held is not seen",
			"repository", repository, "digest", digest, "error", logText(err))
		return true
	}
	var bundles [][]byte
	for _, d := range referrers {
		m, err := g.rc.ManifestGet(ctx, r.SetDigest(d.Digest.String()))
		if gone(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read a referrer of %s@%s: %w", repository, digest, err)
		}
		image, ok := m.(manifest.Imager)
		if !ok {
			continue // an index holds no bundle
		}
		layers, err := image.GetLayers()
		if err != nil {
			return nil, fmt.Errorf("read a referrer of %s@%s: %w", repository, digest, err)
		}
		for _, layer := range layers {
			if layer.MediaType != bundleMediaType {
				continue
			}
			bundle, err := g.blob(ctx, r, layer)
			if gone(err) {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("read a bundle of %s@%s: %w", repository, digest, err)
			}
			bundles = append(bundles, bundle)
			break
		}
	}
	return bundles, nil
}

// blob reads a bundle, one byte past the largest that is verified, so that a larger one is told
// from one of just that size and is refused.
func (g ghcr) blob(ctx context.Context, r ref.Ref, layer descriptor.Descriptor) ([]byte, error) {
	b, err := g.rc.BlobGet(ctx, r, layer)
	if err != nil {
		return nil, err
	}
	defer func() { _ = b.Close() }()
	return io.ReadAll(io.LimitReader(b, maxBundle+1))
}
