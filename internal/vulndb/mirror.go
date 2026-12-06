// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulndb

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/distribution/reference"

	"github.com/ianglennon/tierplan/internal/registry"
	"github.com/ianglennon/tierplan/proto/dbwire"
)

const (
	// ArtifactMediaType is the media type of the one layer of the Trivy DB artifact (D-15 check 1).
	ArtifactMediaType = "application/vnd.aquasec.trivy.db.layer.v1.tar+gzip"
	// BlobTimeout bounds one blob download, from the request to the last byte (D-13).
	BlobTimeout = 30 * time.Minute
)

// DefaultUpstreams are the repositories the mirror reads, in the order it tries them (D-14). The tag is the
// DB schema number.
var DefaultUpstreams = []string{
	"ghcr.io/aquasecurity/trivy-db",
	"mirror.gcr.io/aquasec/trivy-db",
	"public.ecr.aws/aquasecurity/trivy-db",
}

// Outcome states.
const (
	// OutcomeUnchanged: upstream holds the build already promoted.
	OutcomeUnchanged = "unchanged"
	// OutcomePromoted: a new blob passed every check and is now the one in use.
	OutcomePromoted = "promoted"
	// OutcomeFailed: the refresh failed and the previous DB, if any, stays in use.
	OutcomeFailed = "failed"
)

// Outcome is what one Refresh did.
type Outcome struct {
	// State is OutcomeUnchanged, OutcomePromoted or OutcomeFailed.
	State string
	// Ref is the upstream reference the outcome concerns, "<repository>:<schema>".
	Ref string
	// Digest and BuiltAt describe the DB in use after the refresh: the promoted blob, or the one that stays.
	Digest  string
	BuiltAt time.Time
	// Code and Detail are the failure's D-15 code and its human line; empty unless State is OutcomeFailed.
	Code, Detail string
}

// Build is the promoted DB of one schema.
type Build struct {
	Schema  int
	Digest  string
	Size    int64
	BuiltAt time.Time
}

// ErrNotServed is the error of Open for a digest that is neither the promoted blob nor the previous one.
var ErrNotServed = errors.New("vulndb: that blob is not one the mirror serves")

// File is an open blob. It is an *os.File with its size.
type File struct {
	*os.File
	size int64
}

// Size is the compressed size of the blob in bytes.
func (f *File) Size() int64 { return f.size }

// Mirror keeps the server's verified copy of the Trivy DB (D-13 to D-17). The zero value is not usable: set
// Store, Dir, Clients and Settings.
type Mirror struct {
	// Store holds the state row of each schema.
	Store *StateStore
	// Dir is the blob directory root; the blobs of a schema live in Dir/<schema>/.
	Dir string
	// Base is the lifetime of every fetch: it ends when the server stops. Nil means context.Background().
	Base context.Context
	// Clients returns the registry client for a repository reference ("host/path", no tag), with the stored
	// credential for it when there is one and anonymous otherwise. Production wires NewClients.
	Clients func(ctx context.Context, repo string) (*registry.Client, error)
	// Settings reads the DB settings, of which the mirror uses the upstream override. Nil means the defaults.
	Settings func(ctx context.Context) (Settings, error)
	// Limits bounds the unpacked trivy.db. The zero value means dbwire.MirrorLimits.
	Limits dbwire.Limits
	// Clock reads the time. Nil means time.Now.
	Clock func() time.Time
	// Log receives what the mirror did. Nil means slog.Default().
	Log *slog.Logger
	// OnPromote is called after a blob of schema is promoted.
	OnPromote func(schema int)
	// Defaults is the upstream list used when no override is set. Nil means DefaultUpstreams.
	Defaults []string
	// Free reads the free bytes of the volume holding path. Nil means statfs.
	Free func(path string) (uint64, error)
}

// Wait blocks until no fetch of this Mirror is running. Cancel Base first to end them.
func (m *Mirror) Wait() {}

func (m *Mirror) now() time.Time {
	if m.Clock != nil {
		return m.Clock().UTC()
	}
	return time.Now().UTC()
}

func (m *Mirror) log() *slog.Logger {
	if m.Log != nil {
		return m.Log
	}
	return slog.Default()
}

func (m *Mirror) base() context.Context {
	if m.Base != nil {
		return m.Base
	}
	return context.Background()
}

func (m *Mirror) limits() dbwire.Limits {
	if m.Limits == (dbwire.Limits{}) {
		return dbwire.MirrorLimits
	}
	return m.Limits
}

func (m *Mirror) store() storage { return storage{dir: m.Dir} }

// Refresh checks upstream for the DB of schema and promotes a newer build (D-13). The upstreams are tried in
// order, moving on after any error that is the registry's or the network's (D-14); a blob that fails
// verification is the artifact's fault, so it is recorded and the walk stops. A failure of the refresh is an
// Outcome with State OutcomeFailed, not an error; an error is a failure of the mirror's own state.
func (m *Mirror) Refresh(ctx context.Context, schema int) (Outcome, error) {
	if err := m.Store.Ensure(ctx, schema); err != nil {
		return Outcome{}, err
	}
	row, _, err := m.Store.Get(ctx, schema)
	if err != nil {
		return Outcome{}, err
	}
	repos, err := m.upstreams(ctx)
	if err != nil {
		return Outcome{}, err
	}
	var tried []string
	for _, repo := range repos {
		out, soft, err := m.attempt(ctx, schema, repo, row)
		if err != nil {
			return Outcome{}, err
		}
		if !soft {
			return out, nil
		}
		tried = append(tried, out.Detail)
		if ctx.Err() != nil {
			tried = append(tried, "the refresh was stopped: "+ctx.Err().Error())
			break
		}
	}
	ref := row.UpstreamRef
	if ref == "" {
		ref = repos[0] + ":" + strconv.Itoa(schema)
	}
	return m.failure(ctx, schema, row, ref, dbwire.ErrFetchFailed, strings.Join(tried, "; "))
}

// upstreams is the admin's one override when it is set, else the built-in list (D-14).
func (m *Mirror) upstreams(ctx context.Context) ([]string, error) {
	if m.Settings != nil {
		s, err := m.Settings(ctx)
		if err != nil {
			return nil, fmt.Errorf("vulndb: read the settings: %w", err)
		}
		if s.Upstream != "" {
			return []string{s.Upstream}, nil
		}
	}
	if len(m.Defaults) > 0 {
		return m.Defaults, nil
	}
	return DefaultUpstreams, nil
}

// failure records code against the row and returns the failed Outcome. The record is written under a context
// that outlives ctx, so a fetch cut by the server stopping still leaves its reason.
func (m *Mirror) failure(ctx context.Context, schema int, row State, ref, code, detail string) (Outcome, error) {
	if len(detail) > dbwire.MaxDetailLen {
		detail = strings.ToValidUTF8(detail[:dbwire.MaxDetailLen], "")
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := m.Store.RecordFailure(wctx, schema, ref, code, detail, m.now()); err != nil {
		return Outcome{}, err
	}
	m.log().Warn("vulndb: refresh failed", "schema", schema, "ref", ref, "code", code, "detail", detail)
	return Outcome{State: OutcomeFailed, Ref: ref, Digest: row.Digest, BuiltAt: row.BuiltAt, Code: code, Detail: detail}, nil
}

// soft is the Outcome of an upstream that did not answer: nothing is recorded, and the next upstream is tried.
func soft(full string, err error) (Outcome, bool, error) {
	return Outcome{State: OutcomeFailed, Ref: full, Code: dbwire.ErrFetchFailed, Detail: fmt.Sprintf("%s: %v", full, err)}, true, nil
}

// recorded writes a failure and ends the walk.
func (m *Mirror) recorded(ctx context.Context, schema int, row State, ref, code, detail string) (Outcome, bool, error) {
	out, err := m.failure(ctx, schema, row, ref, code, detail)
	return out, false, err
}

// attempt reads one upstream: HEAD, manifest, blob. The bool is true when the upstream could not be read and
// the next one should be tried; the Outcome then holds only the detail line.
func (m *Mirror) attempt(ctx context.Context, schema int, repo string, row State) (Outcome, bool, error) {
	tag := strconv.Itoa(schema)
	full := repo + ":" + tag
	named, err := reference.ParseNormalizedNamed(repo)
	if err != nil {
		return soft(full, errors.New("not a repository reference"))
	}
	path := reference.Path(named)
	cli, err := m.Clients(ctx, repo)
	if err != nil {
		return soft(full, err)
	}
	head, err := cli.ManifestDigest(ctx, path, tag)
	if err != nil {
		return soft(full, err)
	}
	now := m.now()
	if row.Digest != "" && row.ManifestDigest == head && row.UpstreamRef == full {
		if err := m.Store.RecordCheck(ctx, schema, full, head, now); err != nil {
			return Outcome{}, false, err
		}
		return Outcome{State: OutcomeUnchanged, Ref: full, Digest: row.Digest, BuiltAt: row.BuiltAt}, false, nil
	}
	manifest, layers, err := cli.ArtifactLayers(ctx, path, tag)
	if err != nil {
		return soft(full, err)
	}
	if len(layers) != 1 || layers[0].MediaType != ArtifactMediaType {
		return m.recorded(ctx, schema, row, full, dbwire.ErrBadLayout,
			fmt.Sprintf("%s: the artifact must be one layer of %s, it has %d layers", full, ArtifactMediaType, len(layers)))
	}
	layer := layers[0]
	if !dbwire.ValidDigest(layer.Digest) || layer.Size <= 0 {
		return m.recorded(ctx, schema, row, full, dbwire.ErrBadLayout, fmt.Sprintf("%s: the layer has no usable digest or size", full))
	}
	if layer.Digest == row.Digest {
		if err := m.Store.RecordCheck(ctx, schema, full, manifest, now); err != nil {
			return Outcome{}, false, err
		}
		return Outcome{State: OutcomeUnchanged, Ref: full, Digest: row.Digest, BuiltAt: row.BuiltAt}, false, nil
	}
	return m.download(ctx, schema, cli, path, full, manifest, layer, row)
}

// download streams the layer through the .part file and the verifier in one pass, then promotes it.
func (m *Mirror) download(ctx context.Context, schema int, cli *registry.Client, path, full, manifest string, layer registry.Layer, row State) (Outcome, bool, error) {
	bctx, cancel := context.WithTimeout(m.base(), BlobTimeout)
	defer cancel()
	st := m.store()
	p, err := st.Begin(schema, layer.Digest)
	if err != nil {
		return m.recorded(ctx, schema, row, full, dbwire.ErrFetchFailed, err.Error())
	}
	defer p.Abort()
	rc, err := cli.Blob(bctx, path, layer)
	if err != nil {
		return soft(full, err)
	}
	defer func() { _ = rc.Close() }()
	res, err := dbwire.Verify(io.TeeReader(rc, p), dbwire.Want{Digest: layer.Digest, Size: layer.Size, Schema: schema}, m.limits(), nil)
	if err != nil {
		var ve *dbwire.VerifyError
		if errors.As(err, &ve) {
			return m.recorded(ctx, schema, row, full, ve.Code, fmt.Sprintf("%s: %s", full, ve.Detail))
		}
		return soft(full, err)
	}
	if p.Written() != res.Compressed {
		return m.recorded(ctx, schema, row, full, dbwire.ErrTruncated,
			fmt.Sprintf("%s: %d bytes reached the disk of %d read", full, p.Written(), res.Compressed))
	}
	if err := p.Commit(); err != nil {
		return m.recorded(ctx, schema, row, full, dbwire.ErrFetchFailed, err.Error())
	}
	now := m.now()
	err = m.Store.RecordPromotion(ctx, schema, Promotion{
		Digest: layer.Digest, Size: res.Compressed, SHA256: res.SHA256, UnpackedSize: res.UnpackedBytes,
		BuiltAt: res.UpdatedAt, FetchedAt: now, CheckedAt: now, UpstreamRef: full, ManifestDigest: manifest,
	})
	if err != nil {
		return Outcome{}, false, err
	}
	m.log().Info("vulndb: promoted a DB", "schema", schema, "ref", full, "digest", layer.Digest, "built_at", res.UpdatedAt)
	if m.OnPromote != nil {
		m.OnPromote(schema)
	}
	return Outcome{State: OutcomePromoted, Ref: full, Digest: layer.Digest, BuiltAt: res.UpdatedAt}, false, nil
}

// Latest is the promoted build of schema; the bool is false when the schema has none. What it names is a
// promoted blob and its age is metadata.json UpdatedAt as read at promotion, so a stale DB never looks fresh.
func (m *Mirror) Latest(schema int) (Build, bool) {
	row, ok, err := m.Store.Get(m.base(), schema)
	if err != nil {
		m.log().Warn("vulndb: read the mirror state", "schema", schema, "err", err)
		return Build{}, false
	}
	if !ok || row.Digest == "" {
		return Build{}, false
	}
	return Build{Schema: schema, Digest: row.Digest, Size: row.Size, BuiltAt: row.BuiltAt}, true
}

// Open opens the blob with digest for reading, but only when it is the promoted blob of schema or the one
// before it. A .part is never opened.
func (m *Mirror) Open(schema int, digest string) (*File, error) {
	row, ok, err := m.Store.Get(m.base(), schema)
	if err != nil {
		return nil, err
	}
	if !ok || digest == "" || (digest != row.Digest && digest != row.PrevDigest) {
		return nil, ErrNotServed
	}
	path, err := m.store().blobPath(schema, digest)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(path) //nolint:gosec // G304: built from an integer and a validated digest under the data directory
	if err != nil {
		return nil, fmt.Errorf("vulndb: open the blob: %w", err)
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("vulndb: stat the blob: %w", err)
	}
	return &File{File: f, size: fi.Size()}, nil
}

// Browser picks the stored credential for a repository. *registry.Resolver is one.
type Browser interface {
	ForBrowse(ctx context.Context, envID string, visible func(registry.Candidate) bool, ref registry.Ref) (*registry.ResolvedCredential, error)
}

// NewClients returns the Clients function of production: the instance's stored credential for the repository,
// chosen by ForBrowse, or none, and a registry client over egress that may read the DB layer of about 150 MB
// (NewMirrorClient).
func NewClients(b Browser, egress registry.EgressPolicy, version string, log *slog.Logger) func(ctx context.Context, repo string) (*registry.Client, error) {
	return func(ctx context.Context, repo string) (*registry.Client, error) {
		ref, err := registry.ParseRef(repo)
		if err != nil {
			return nil, err
		}
		cred, err := b.ForBrowse(ctx, "", nil, ref)
		if err != nil {
			return nil, err
		}
		o := registry.HostOptions{Host: ref.Domain}
		if cred != nil {
			o = cred.HostOptions
		}
		return registry.NewMirrorClient(o, egress, version, log), nil
	}
}
