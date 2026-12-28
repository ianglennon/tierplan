// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"context"
	_ "embed" // the built-in trusted root
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/tuf"
	"github.com/theupdateframework/go-tuf/v2/metadata"
	"github.com/theupdateframework/go-tuf/v2/metadata/fetcher"

	"github.com/ianglennon/tierplan/internal/buildinfo"
)

// builtInRoot is the public sigstore trusted root as it was when this binary was built (D-14).
//
//go:embed trusted_root.json
var builtInRoot []byte

const (
	// trustCacheDir is where in the data directory the metadata of sigstore's mirror and its trusted
	// root are kept.
	trustCacheDir = "sigstore-tuf"
	// trustTarget is the file of the mirror that is the trusted root.
	trustTarget = "trusted_root.json"
)

// ErrNoTrustRoot is what Load answers when there is no trusted root to judge signatures with.
var ErrNoTrustRoot = errors.New("there is no usable trusted root")

// Trust gives the trusted root that signatures are judged against.
type Trust interface {
	// Load reads the root. It is called when a round has something to verify, never at start.
	Load(ctx context.Context) (root.TrustedMaterial, error)
	// LoadLocal is Load for an update that is about to start, which must not wait for a mirror (D-62):
	// it takes a root that is here already, and makes a request only when none is usable.
	LoadLocal(ctx context.Context) (root.TrustedMaterial, error)
}

// tufTrust is the Trust of a server. Load takes the first of these that there is (D-14, D-39):
//
//  1. the root that sigstore's TUF mirror has now, which it keeps in the data directory;
//  2. the root kept there, while its metadata has not expired, without any request;
//  3. the root that was built into the server.
//
// LoadLocal takes the second and the third before the first. Either reads the root when it is called
// and keeps none of it, and starts nothing: sigstore's root that refreshes itself on a timer is not
// used, as it would ask the mirror while the check is off (D-15).
type tufTrust struct {
	dataDir string
	client  *http.Client
	// asked, when set, is the client of what a person asked for, which the check's switch does not
	// hold.
	asked     *http.Client
	userAgent string
	embedded  []byte
	log       *slog.Logger
	// mirror and anchor are the TUF repository and the root that it has to be signed by. They are
	// fields for the tests only.
	mirror string
	anchor []byte
}

// newTrust is the Trust of a server whose requests client makes. embedded is the root of the third
// step; nil is the built-in one. Without dataDir nothing is kept.
func newTrust(dataDir string, client *http.Client, userAgent string, embedded []byte, log *slog.Logger) *tufTrust {
	if embedded == nil {
		embedded = builtInRoot
	}
	return &tufTrust{
		dataDir: dataDir, client: client, userAgent: userAgent, embedded: embedded, log: log,
		mirror: tuf.DefaultMirror, anchor: tuf.DefaultRoot(),
	}
}

// FetchTrustedRoot is the trusted root as sigstore's mirror has it now, verified, as the bytes that
// are signed. It is the server's own first step, over a cache of its own that it removes again, so
// what it gives is what a server would accept. There is nothing it falls back to. The tool that
// refreshes the built-in file uses it (scripts/release-trusted-root.go). transport makes the
// requests, behind a Guard; nil is the network.
func FetchTrustedRoot(ctx context.Context, transport http.RoundTripper) ([]byte, error) {
	return fetchTrustedRoot(ctx, transport, tuf.DefaultRoot())
}

// fetchTrustedRoot is FetchTrustedRoot with the root that the repository has to be signed by.
func fetchTrustedRoot(ctx context.Context, transport http.RoundTripper, anchor []byte) ([]byte, error) {
	dir, err := os.MkdirTemp("", "tierplan-tuf-")
	if err != nil {
		return nil, fmt.Errorf("make a directory for the metadata: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	version := buildinfo.Get().Version
	userAgent := userAgentOf(version)
	if transport == nil {
		transport = newBase(userAgent)
	}
	client := newClient(NewGuard(transport, version, func() bool { return true }, wallClock{}))
	t := newTrust(dir, client, userAgent, nil, slog.Default())
	t.anchor = anchor

	repository, err := tuf.New(t.options(t.fromMirror(ctx)))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", t.mirror, err)
	}
	b, err := repository.GetTarget(trustTarget)
	if err != nil {
		return nil, fmt.Errorf("read %s from %s: %w", trustTarget, t.mirror, err)
	}
	return b, nil
}

// Load is Trust's. When ctx ends it answers ctx's error and takes no other root.
func (t *tufTrust) Load(ctx context.Context) (root.TrustedMaterial, error) {
	r, err := root.FetchTrustedRootWithOptions(t.options(t.fromMirror(ctx)))
	if err == nil {
		return r, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	t.log.Warn("release check: the trusted root was not read from the mirror", "reason", whyNoRoot(err))

	switch {
	case t.dataDir == "":
	case cacheDamaged(err):
		// Nothing is left to read, and the next check makes the directory again.
		if err := os.RemoveAll(t.cacheDir()); err != nil {
			t.log.Warn("release check: the damaged cache of the trusted root was not removed", "error", err)
		}
	default:
		if kept, err := t.fromCache(); err == nil {
			return kept, nil
		}
	}
	return t.fromBuild()
}

// LoadLocal is Trust's. It leaves a damaged cache as it is: Load removes it when it next reads.
func (t *tufTrust) LoadLocal(ctx context.Context) (root.TrustedMaterial, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if t.dataDir != "" {
		if r, err := t.fromCache(); err == nil {
			return r, nil
		}
	}
	if r, err := t.fromBuild(); err == nil {
		return r, nil
	}
	return t.Load(ctx)
}

// fromCache is the root kept in the data directory, while its metadata has not expired. It makes no
// request.
func (t *tufTrust) fromCache() (root.TrustedMaterial, error) {
	// An expired cache goes to the mirror again even so, which noRequests ends.
	r, err := root.FetchTrustedRootWithOptions(t.options(noRequests{}).WithForceCache())
	if err != nil {
		t.log.Warn("release check: the trusted root was not read from the cache", "reason", whyNoRoot(err))
		return nil, err
	}
	return r, nil
}

// fromBuild is the root that was built into the server.
func (t *tufTrust) fromBuild() (root.TrustedMaterial, error) {
	r, err := root.NewTrustedRootFromJSON(t.embedded)
	if err != nil {
		return nil, fmt.Errorf("%w: the built-in one: %w", ErrNoTrustRoot, err)
	}
	return r, nil
}

func (t *tufTrust) cacheDir() string { return filepath.Join(t.dataDir, trustCacheDir) }

// options are the TUF client's, with f for its requests. They are made anew for each step, since
// the With methods change what they are called on.
func (t *tufTrust) options(f fetcher.Fetcher) *tuf.Options {
	o := tuf.DefaultOptions().WithRepositoryBaseURL(t.mirror).WithRoot(t.anchor).WithFetcher(f)
	if t.dataDir == "" {
		return o.WithDisableLocalCache()
	}
	return o.WithCachePath(t.cacheDir())
}

// fromMirror is the fetcher that asks the mirror: go-tuf's own, which tries once, over the guarded
// client, and bound to ctx.
func (t *tufTrust) fromMirror(ctx context.Context) fetcher.Fetcher {
	inner := fetcher.NewDefaultFetcher()
	inner.SetHTTPUserAgent(t.userAgent)
	inner.SetHTTPClient(clientFor(ctx, t.client, t.asked))
	return mirrorFetcher{ctx: ctx, inner: inner}
}

// mirrorFetcher puts the check's context on each request, so that turning the check off also ends a
// request that is under way (D-20): sigstore-go gives go-tuf none. It has DownloadFile alone, since
// go-tuf would call DownloadFileContext with a context of its own. Errors are passed on as they
// are: go-tuf ends the chain of roots at a 404 it can recognise.
type mirrorFetcher struct {
	ctx   context.Context
	inner *fetcher.DefaultFetcher
}

func (f mirrorFetcher) DownloadFile(url string, maxLength int64, _ time.Duration) ([]byte, error) {
	return f.inner.DownloadFileContext(f.ctx, url, maxLength)
}

// errNoRequests is what a step that reads the cache alone answers to any request.
var errNoRequests = errors.New("the cache is missing or has expired")

// noRequests is the fetcher of that step.
type noRequests struct{}

func (noRequests) DownloadFile(string, int64, time.Duration) ([]byte, error) {
	return nil, errNoRequests
}

// cacheDamaged says that err is the cache's own: a file or directory of it could not be made or
// written. Neither a mirror that cannot be reached nor anything a mirror sends is such an error, so
// this never drops the metadata go-tuf refuses older metadata by. A file that is merely torn is
// none either: go-tuf reads the mirror's in its place.
func cacheDamaged(err error) bool {
	var request *url.Error
	var path *fs.PathError
	var link *os.LinkError
	return !errors.As(err, &request) && (errors.As(err, &path) || errors.As(err, &link))
}

// whyNoRoot says why a step gave no trusted root, in words of TierPlan's own: the error of a
// library can quote what the mirror sent.
func whyNoRoot(err error) string {
	var (
		status   *metadata.ErrDownloadHTTP
		dial     *net.OpError
		request  *url.Error
		expired  *metadata.ErrExpiredMetadata
		older    *metadata.ErrBadVersionNumber
		unsigned *metadata.ErrUnsignedMetadata
		mismatch *metadata.ErrLengthOrHashMismatch
		unread   *metadata.ErrDeserialization
		path     *fs.PathError
		link     *os.LinkError
	)
	switch {
	case errors.Is(err, errNoRequests):
		return errNoRequests.Error()
	case errors.Is(err, ErrOff):
		return ErrOff.Error()
	case errors.Is(err, ErrRateLimited):
		return ErrRateLimited.Error()
	case errors.As(err, &status):
		return fmt.Sprintf("the mirror answered %d", status.StatusCode)
	case errors.As(err, &dial):
		return "the mirror was not reached: " + dial.Error()
	case errors.As(err, &request):
		return "the mirror was not reached"
	case errors.As(err, &expired):
		return "the metadata has expired"
	case errors.As(err, &older):
		return "the metadata is older than what is kept"
	case errors.As(err, &unsigned):
		return "the metadata is not signed by the keys trusted for it"
	case errors.As(err, &mismatch):
		return "a file does not match its metadata"
	case errors.As(err, &unread):
		return "the metadata could not be read"
	case errors.As(err, &path):
		return path.Error()
	case errors.As(err, &link):
		return link.Error()
	}
	return "the trusted root could not be read"
}
