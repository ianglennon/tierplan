// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulndb

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/registry"
	"github.com/ianglennon/tierplan/internal/registry/registrytest"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/proto/dbwire"
	"github.com/ianglennon/tierplan/proto/dbwire/dbwiretest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

const trivyRepoPath = "aquasecurity/trivy-db"

// fixtureLimits lets the 64 KiB fixture DB through; the production floor is 0.5 GiB (Pitfall 8).
var fixtureLimits = dbwire.Limits{MinUnpacked: 0, MaxUnpacked: 1 << 20}

// clock is an injected clock the tests read and move.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// endpoint is a registry a Mirror can reach: its host and the egress policy that trusts its certificate.
type endpoint struct {
	host   string
	egress registry.EgressPolicy
}

func ep(r *registrytest.Registry) endpoint { return endpoint{host: r.Host(), egress: r.EgressPolicy()} }

// brokenEndpoint is a registry that answers every request with 500.
func brokenEndpoint(t *testing.T) endpoint {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	return endpoint{host: strings.TrimPrefix(srv.URL, "https://"), egress: registry.NewEgressPolicy(nil).WithRootCAs(pool)}
}

// rig is a Mirror over a fresh store and directory, wired to the registries a test lists.
type rig struct {
	m     *Mirror
	ss    *StateStore
	dir   string
	clock *clock
	// mu guards settings and creds, which a test may change between refreshes.
	mu       sync.Mutex
	settings Settings
	creds    map[string]registry.HostOptions
	eps      map[string]endpoint
}

func (r *rig) setUpstream(u string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.settings.Upstream = u
}

// setCredential makes the mirror sign in to host with a stored login.
func (r *rig) setCredential(host, user, password string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.creds[host] = registry.HostOptions{Host: host, Username: user, Password: password}
}

// client answers a repository reference with a client for the endpoint whose host it names, signed in when a
// credential is stored for that host.
func (r *rig) client(_ context.Context, repo string) (*registry.Client, error) {
	host, _, _ := strings.Cut(repo, "/")
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.eps[host]
	if !ok {
		return registry.NewMirrorClient(registry.HostOptions{Host: host}, registry.NewEgressPolicy(nil), "test", discardLog()), nil
	}
	o := registry.HostOptions{Host: host}
	if c, ok := r.creds[host]; ok {
		o = c
	}
	return registry.NewMirrorClient(o, e.egress, "test", discardLog()), nil
}

func discardLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// newRig builds a Mirror whose default upstream list is the given endpoints' trivy-db repositories, in order.
func newRig(t *testing.T, eps ...endpoint) *rig {
	t.Helper()
	rg := &rig{dir: t.TempDir(), clock: newClock(), settings: DefaultSettings(),
		creds: map[string]registry.HostOptions{}, eps: map[string]endpoint{}}
	var defaults []string
	for _, e := range eps {
		rg.eps[e.host] = e
		defaults = append(defaults, e.host+"/"+trivyRepoPath)
	}
	rg.ss = NewStateStore(storetest.New(t), rg.clock.Now)
	base, cancel := context.WithCancel(context.Background())
	rg.m = &Mirror{
		Store: rg.ss, Dir: rg.dir, Base: base, Clients: rg.client,
		Settings: func(context.Context) (Settings, error) {
			rg.mu.Lock()
			defer rg.mu.Unlock()
			return rg.settings, nil
		},
		Limits: fixtureLimits, Clock: rg.clock.Now, Log: discardLog(), Defaults: defaults,
		Free: func(string) (uint64, error) { return 1 << 40, nil },
	}
	t.Cleanup(func() {
		cancel()
		rg.m.Wait()
	})
	return rg
}

func publish(r *registrytest.Registry, blob dbwiretest.Blob) registrytest.Manifest {
	m := registrytest.Artifact(ArtifactMediaType, blob.Bytes)
	r.SetTag(trivyRepoPath, "2", m)
	return m
}

func readAll(t *testing.T, f *File) []byte {
	t.Helper()
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRefreshPromotesTheFixtureFromAFakeRegistry(t *testing.T) {
	blob := dbwiretest.FixtureBlob(t)
	reg := registrytest.New(t, registrytest.Options{RedirectBlobs: true})
	m1 := publish(reg, blob)
	rg := newRig(t, ep(reg))
	ctx := testsupport.Context(t)

	if _, ok := rg.m.Latest(blob.Schema); ok {
		t.Fatal("Latest answers before anything was promoted")
	}
	out, err := rg.m.Refresh(ctx, blob.Schema)
	if err != nil {
		t.Fatal(err)
	}
	if out.State != OutcomePromoted || out.Digest != blob.Digest {
		t.Fatalf("first refresh = %+v, want promoted %s", out, blob.Digest)
	}
	if reg.BlobGets() != 1 {
		t.Fatalf("blob GETs = %d, want 1 (through the redirect)", reg.BlobGets())
	}

	row, ok, err := rg.ss.Get(ctx, blob.Schema)
	if err != nil || !ok {
		t.Fatalf("state row: ok %v err %v", ok, err)
	}
	if row.Digest != blob.Digest || !row.BuiltAt.Equal(blob.UpdatedAt) || row.Size != blob.Size ||
		row.ManifestDigest != m1.Digest() || row.UpstreamRef != reg.Host()+"/"+trivyRepoPath+":2" ||
		!row.FetchedAt.Equal(rg.clock.Now()) || row.UnpackedSize != blob.UnpackedBytes {
		t.Fatalf("state row = %+v", row)
	}

	b, ok := rg.m.Latest(blob.Schema)
	if !ok || b.Digest != blob.Digest || b.Size != blob.Size || !b.BuiltAt.Equal(blob.UpdatedAt) {
		t.Fatalf("Latest = %+v, %v", b, ok)
	}
	f, err := rg.m.Open(blob.Schema, b.Digest)
	if err != nil {
		t.Fatal(err)
	}
	if f.Size() != blob.Size {
		t.Fatalf("Open size = %d, want %d", f.Size(), blob.Size)
	}
	if got := readAll(t, f); !bytes.Equal(got, blob.Bytes) {
		t.Fatal("Open served other bytes than the upstream's blob")
	}
	if ents, _ := os.ReadDir(filepath.Join(rg.dir, "2")); len(ents) != 1 || strings.HasSuffix(ents[0].Name(), ".part") {
		t.Fatalf("blob directory holds %v, want the one finished blob", ents)
	}

	heads, gets := reg.Heads(), reg.Gets()
	out, err = rg.m.Refresh(ctx, blob.Schema)
	if err != nil {
		t.Fatal(err)
	}
	if out.State != OutcomeUnchanged {
		t.Fatalf("second refresh = %+v, want unchanged", out)
	}
	if reg.Heads() != heads+1 || reg.Gets() != gets || reg.BlobGets() != 1 {
		t.Fatalf("second refresh made %d HEADs, %d manifest GETs, %d blob GETs; want one HEAD only",
			reg.Heads()-heads, reg.Gets()-gets, reg.BlobGets()-1)
	}
}

// The two refusal helpers for the ordering tests.

func upstreamRef(e endpoint) string { return e.host + "/" + trivyRepoPath + ":2" }

func mustRow(t *testing.T, rg *rig, schema int) State {
	t.Helper()
	row, ok, err := rg.ss.Get(testsupport.Context(t), schema)
	if err != nil || !ok {
		t.Fatalf("state row of schema %d: ok %v err %v", schema, ok, err)
	}
	return row
}

func TestRefreshFallsBackFromARateLimitToTheNextUpstream(t *testing.T) {
	blob := dbwiretest.FixtureBlob(t)
	first := registrytest.New(t, registrytest.Options{})
	second := registrytest.New(t, registrytest.Options{})
	third := registrytest.New(t, registrytest.Options{})
	publish(first, blob)
	publish(second, blob)
	publish(third, blob)
	first.SetRateLimitAfter(0)
	rg := newRig(t, ep(first), ep(second), ep(third))

	out, err := rg.m.Refresh(testsupport.Context(t), blob.Schema)
	if err != nil {
		t.Fatal(err)
	}
	if out.State != OutcomePromoted || out.Ref != upstreamRef(ep(second)) {
		t.Fatalf("outcome = %+v, want promoted from the second upstream", out)
	}
	if row := mustRow(t, rg, blob.Schema); row.UpstreamRef != upstreamRef(ep(second)) || row.Digest != blob.Digest {
		t.Fatalf("row = %+v, want the second upstream's reference", row)
	}
	if third.Heads()+third.Gets() != 0 {
		t.Fatal("the third upstream was asked although the second answered")
	}
}

func TestRefreshFallsBackFromAServerError(t *testing.T) {
	blob := dbwiretest.FixtureBlob(t)
	second := registrytest.New(t, registrytest.Options{})
	publish(second, blob)
	rg := newRig(t, brokenEndpoint(t), ep(second))

	out, err := rg.m.Refresh(testsupport.Context(t), blob.Schema)
	if err != nil {
		t.Fatal(err)
	}
	if out.State != OutcomePromoted || out.Ref != upstreamRef(ep(second)) {
		t.Fatalf("outcome = %+v, want promoted from the second upstream", out)
	}
}

func TestRefreshFailsNamingEachUpstreamAndKeepsThePreviousDB(t *testing.T) {
	blob := dbwiretest.FixtureBlob(t)
	a := registrytest.New(t, registrytest.Options{})
	b := registrytest.New(t, registrytest.Options{})
	publish(a, blob)
	rg := newRig(t, ep(a), ep(b))
	ctx := testsupport.Context(t)
	if out, err := rg.m.Refresh(ctx, blob.Schema); err != nil || out.State != OutcomePromoted {
		t.Fatalf("first refresh = %+v, %v", out, err)
	}

	// Both upstreams now refuse: the first with a rate limit, the second has nothing under the tag.
	a.SetRateLimitAfter(0)
	out, err := rg.m.Refresh(ctx, blob.Schema)
	if err != nil {
		t.Fatal(err)
	}
	if out.State != OutcomeFailed || out.Code != dbwire.ErrFetchFailed {
		t.Fatalf("outcome = %+v, want failed fetch_failed", out)
	}
	for _, e := range []endpoint{ep(a), ep(b)} {
		if !strings.Contains(out.Detail, upstreamRef(e)) {
			t.Fatalf("detail %q does not name %s", out.Detail, upstreamRef(e))
		}
	}
	row := mustRow(t, rg, blob.Schema)
	if row.Digest != blob.Digest || row.LastErrorCode != dbwire.ErrFetchFailed || row.ConsecutiveFailures != 1 {
		t.Fatalf("row after the failure = %+v", row)
	}
	if got, ok := rg.m.Latest(blob.Schema); !ok || got.Digest != blob.Digest {
		t.Fatalf("Latest after the failure = %+v, %v; the previous DB must stay", got, ok)
	}
}

func TestRefreshOverrideUsesTheStoredCredentialAndSkipsTheDefaults(t *testing.T) {
	blob := dbwiretest.FixtureBlob(t)
	private := registrytest.New(t, registrytest.Options{User: "mirror", Password: "s3cret"})
	publish(private, blob)
	def := registrytest.New(t, registrytest.Options{})
	publish(def, blob)
	rg := newRig(t, ep(def), ep(private))
	rg.setUpstream(private.Host() + "/" + trivyRepoPath)
	ctx := testsupport.Context(t)

	// No stored credential for the override's host: the sign-in is refused and nothing is promoted.
	out, err := rg.m.Refresh(ctx, blob.Schema)
	if err != nil {
		t.Fatal(err)
	}
	if out.State != OutcomeFailed || out.Code != dbwire.ErrFetchFailed {
		t.Fatalf("without a credential: %+v, want failed fetch_failed", out)
	}
	if strings.Contains(out.Detail, "s3cret") {
		t.Fatal("the failure detail holds the password")
	}

	rg.setCredential(private.Host(), "mirror", "s3cret")
	out, err = rg.m.Refresh(ctx, blob.Schema)
	if err != nil {
		t.Fatal(err)
	}
	if out.State != OutcomePromoted || out.Ref != upstreamRef(ep(private)) {
		t.Fatalf("with the credential: %+v, want promoted from the override", out)
	}
	if def.Heads()+def.Gets()+def.BlobGets() != 0 {
		t.Fatal("the default list was tried although an override is set")
	}
}

func TestRefreshHeadSkipSpendsNoGetUntilTheManifestMoves(t *testing.T) {
	blob := dbwiretest.FixtureBlob(t)
	reg := registrytest.New(t, registrytest.Options{})
	publish(reg, blob)
	rg := newRig(t, ep(reg))
	ctx := testsupport.Context(t)
	if out, err := rg.m.Refresh(ctx, blob.Schema); err != nil || out.State != OutcomePromoted {
		t.Fatalf("first refresh = %+v, %v", out, err)
	}

	// Unchanged manifest: one HEAD and no GET of any kind.
	heads, gets, blobs := reg.Heads(), reg.Gets(), reg.BlobGets()
	rg.clock.Advance(time.Hour)
	out, err := rg.m.Refresh(ctx, blob.Schema)
	if err != nil || out.State != OutcomeUnchanged {
		t.Fatalf("unchanged refresh = %+v, %v", out, err)
	}
	if reg.Heads() != heads+1 || reg.Gets() != gets || reg.BlobGets() != blobs {
		t.Fatalf("unchanged refresh: HEADs +%d, manifest GETs +%d, blob GETs +%d; want +1, +0, +0",
			reg.Heads()-heads, reg.Gets()-gets, reg.BlobGets()-blobs)
	}
	if row := mustRow(t, rg, blob.Schema); !row.LastCheckAt.Equal(rg.clock.Now()) {
		t.Fatalf("the check was not recorded: last_check_at %v, want %v", row.LastCheckAt, rg.clock.Now())
	}

	// Republished manifest, same layer: one manifest GET, no blob GET, and the row's manifest digest moves.
	moved := registrytest.ArtifactNoted(ArtifactMediaType, "republished", blob.Bytes)
	reg.SetTag(trivyRepoPath, "2", moved)
	heads, gets, blobs = reg.Heads(), reg.Gets(), reg.BlobGets()
	out, err = rg.m.Refresh(ctx, blob.Schema)
	if err != nil || out.State != OutcomeUnchanged {
		t.Fatalf("republished refresh = %+v, %v", out, err)
	}
	if reg.Heads() != heads+1 || reg.Gets() != gets+1 || reg.BlobGets() != blobs {
		t.Fatalf("republished refresh: HEADs +%d, manifest GETs +%d, blob GETs +%d; want +1, +1, +0",
			reg.Heads()-heads, reg.Gets()-gets, reg.BlobGets()-blobs)
	}
	if row := mustRow(t, rg, blob.Schema); row.ManifestDigest != moved.Digest() || row.Digest != blob.Digest {
		t.Fatalf("row = %+v, want manifest digest %s and the same layer", row, moved.Digest())
	}
}

func TestRefreshRefusesABlobOfAnotherSchema(t *testing.T) {
	v3 := dbwiretest.BuildBlob(t, dbwiretest.Options{Version: 3})
	reg := registrytest.New(t, registrytest.Options{})
	publish(reg, v3) // under :2
	rg := newRig(t, ep(reg))

	out, err := rg.m.Refresh(testsupport.Context(t), 2)
	if err != nil {
		t.Fatal(err)
	}
	if out.State != OutcomeFailed || out.Code != dbwire.ErrWrongSchema {
		t.Fatalf("outcome = %+v, want failed wrong_schema", out)
	}
	if row := mustRow(t, rg, 2); row.Digest != "" || row.LastErrorCode != dbwire.ErrWrongSchema {
		t.Fatalf("row = %+v, want nothing promoted and wrong_schema recorded", row)
	}
	if _, ok := rg.m.Latest(2); ok {
		t.Fatal("Latest names a DB that was refused")
	}
	if ents, _ := os.ReadDir(filepath.Join(rg.dir, "2")); len(ents) != 0 {
		t.Fatalf("blob directory holds %v after a refusal", ents)
	}
}

func TestRefreshRefusesAnArtifactLayoutBeforeAnyBlobGet(t *testing.T) {
	blob := dbwiretest.FixtureBlob(t)
	other := append([]byte(nil), blob.Bytes...)
	other = append(other, 0)
	cases := map[string]registrytest.Manifest{
		"two layers":         registrytest.ArtifactLayers(ArtifactMediaType, blob.Bytes, other),
		"another media type": registrytest.Artifact("application/octet-stream", blob.Bytes),
	}
	for name, m := range cases {
		t.Run(name, func(t *testing.T) {
			reg := registrytest.New(t, registrytest.Options{})
			reg.SetTag(trivyRepoPath, "2", m)
			rg := newRig(t, ep(reg))
			out, err := rg.m.Refresh(testsupport.Context(t), 2)
			if err != nil {
				t.Fatal(err)
			}
			if out.State != OutcomeFailed || out.Code != dbwire.ErrBadLayout {
				t.Fatalf("outcome = %+v, want failed bad_layout", out)
			}
			if reg.BlobGets() != 0 {
				t.Fatalf("blob GETs = %d, want none for a refused layout", reg.BlobGets())
			}
		})
	}
}

// fakeUpstream is a registry for one repository and tag that serves a blob the way a test needs it served:
// whole, cut half way, or held half way until the test lets it go. registrytest cannot do the last two.
type fakeUpstream struct {
	srv *httptest.Server
	t   *testing.T

	mu       sync.Mutex
	blob     dbwiretest.Blob
	manifest []byte
	mdigest  string
	cut      bool
	hold     bool

	blobGets atomic.Int64
	// reached is closed once a held download has written its first half; release lets it go on.
	reached chan struct{}
	release chan struct{}
	once    sync.Once
}

func newFakeUpstream(t *testing.T) *fakeUpstream {
	t.Helper()
	f := &fakeUpstream{t: t, reached: make(chan struct{}), release: make(chan struct{})}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeUpstream) endpoint() endpoint {
	pool := x509.NewCertPool()
	pool.AddCert(f.srv.Certificate())
	return endpoint{host: strings.TrimPrefix(f.srv.URL, "https://"), egress: registry.NewEgressPolicy(nil).WithRootCAs(pool)}
}

// serveBlob makes tag 2 name an artifact of b.
func (f *fakeUpstream) serveBlob(b dbwiretest.Blob) {
	body, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.manifest.v1+json",
		"config":        map[string]any{"mediaType": "application/vnd.oci.empty.v1+json", "digest": "sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a", "size": 2},
		"layers":        []any{map[string]any{"mediaType": ArtifactMediaType, "digest": b.Digest, "size": b.Size}},
	})
	if err != nil {
		f.t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blob, f.manifest, f.mdigest = b, body, "sha256:"+hex.EncodeToString(sum[:])
}

func (f *fakeUpstream) setMode(cut, hold bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cut, f.hold = cut, hold
}

func (f *fakeUpstream) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	blob, manifest, mdigest, cut, hold := f.blob, f.manifest, f.mdigest, f.cut, f.hold
	f.mu.Unlock()
	switch {
	case r.URL.Path == "/v2/" || r.URL.Path == "/v2":
		w.WriteHeader(http.StatusOK)
	case strings.Contains(r.URL.Path, "/manifests/"):
		w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
		w.Header().Set("Docker-Content-Digest", mdigest)
		w.Header().Set("Content-Length", strconv.Itoa(len(manifest)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(manifest)
		}
	case strings.Contains(r.URL.Path, "/blobs/"):
		if r.Method == http.MethodGet {
			f.blobGets.Add(1)
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(blob.Bytes)))
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead {
			return
		}
		half := len(blob.Bytes) / 2
		_, _ = w.Write(blob.Bytes[:half])
		switch {
		case cut:
			return // fewer bytes than Content-Length: the server drops the connection
		case hold:
			_ = http.NewResponseController(w).Flush()
			f.once.Do(func() { close(f.reached) })
			select {
			case <-f.release:
			case <-r.Context().Done():
				return
			}
		}
		_, _ = w.Write(blob.Bytes[half:])
	default:
		http.NotFound(w, r)
	}
}

// buildAt is a fixture blob built at a given time, so two of them differ in bytes and in digest.
func buildAt(t *testing.T, at time.Time) dbwiretest.Blob {
	t.Helper()
	return dbwiretest.BuildBlob(t, dbwiretest.Options{UpdatedAt: at})
}

func blobFiles(t *testing.T, rg *rig, schema int) []string {
	t.Helper()
	ents, err := os.ReadDir(filepath.Join(rg.dir, strconv.Itoa(schema)))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}

func fileOf(b dbwiretest.Blob) string { return strings.TrimPrefix(b.Digest, "sha256:") + ".tar.gz" }

func TestRefreshKeepsOnePreviousBlobForRollback(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	b1, b2, b3 := buildAt(t, t0), buildAt(t, t0.Add(6*time.Hour)), buildAt(t, t0.Add(12*time.Hour))
	reg := registrytest.New(t, registrytest.Options{})
	rg := newRig(t, ep(reg))
	ctx := testsupport.Context(t)
	refresh := func(b dbwiretest.Blob) {
		t.Helper()
		publish(reg, b)
		if out, err := rg.m.Refresh(ctx, 2); err != nil || out.State != OutcomePromoted || out.Digest != b.Digest {
			t.Fatalf("refresh to %s = %+v, %v", b.Digest, out, err)
		}
	}

	refresh(b1)
	if got := blobFiles(t, rg, 2); len(got) != 1 {
		t.Fatalf("after the first promotion: %v", got)
	}
	refresh(b2)
	want := []string{fileOf(b1), fileOf(b2)}
	sort.Strings(want)
	if got := blobFiles(t, rg, 2); !slices.Equal(got, want) {
		t.Fatalf("after the second promotion the directory holds %v, want both blobs %v", got, want)
	}
	prev, err := rg.m.Open(2, b1.Digest)
	if err != nil {
		t.Fatalf("the previous blob is not served for rollback: %v", err)
	}
	if got := readAll(t, prev); !bytes.Equal(got, b1.Bytes) {
		t.Fatal("the previous blob's bytes changed")
	}
	if row := mustRow(t, rg, 2); row.Digest != b2.Digest || row.PrevDigest != b1.Digest {
		t.Fatalf("row = %+v, want digest B and previous A", row)
	}

	refresh(b3)
	want = []string{fileOf(b2), fileOf(b3)}
	sort.Strings(want)
	if got := blobFiles(t, rg, 2); !slices.Equal(got, want) {
		t.Fatalf("after the third promotion the directory holds %v, want %v", got, want)
	}
	if _, err := rg.m.Open(2, b1.Digest); !errors.Is(err, ErrNotServed) {
		t.Fatalf("Open of the deleted first blob = %v, want ErrNotServed", err)
	}
	if _, err := rg.m.Open(2, "sha256:"+strings.Repeat("0", 64)); !errors.Is(err, ErrNotServed) {
		t.Fatalf("Open of an unknown digest = %v, want ErrNotServed", err)
	}
}

func TestRefreshPreflightRefusesWithNoSpaceBeforeAnyBlobGet(t *testing.T) {
	blob := dbwiretest.FixtureBlob(t)
	reg := registrytest.New(t, registrytest.Options{})
	publish(reg, blob)
	rg := newRig(t, ep(reg))
	need := uint64(2*blob.Size) + 256<<20 //nolint:gosec // G115: the fixture blob is a few KiB
	rg.m.Free = func(string) (uint64, error) { return need - 1, nil }

	out, err := rg.m.Refresh(testsupport.Context(t), 2)
	if err != nil {
		t.Fatal(err)
	}
	if out.State != OutcomeFailed || out.Code != dbwire.ErrNoSpace {
		t.Fatalf("outcome = %+v, want failed no_space", out)
	}
	if reg.BlobGets() != 0 {
		t.Fatalf("blob GETs = %d, want none after a failed preflight", reg.BlobGets())
	}
	if got := blobFiles(t, rg, 2); len(got) != 0 {
		t.Fatalf("a refused preflight left %v on disk", got)
	}

	rg.m.Free = func(string) (uint64, error) { return need, nil }
	if out, err := rg.m.Refresh(testsupport.Context(t), 2); err != nil || out.State != OutcomePromoted {
		t.Fatalf("with exactly enough room: %+v, %v", out, err)
	}
}

func TestSweepRemovesWhatACrashLeftAndNeverServesIt(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	b1, b2 := buildAt(t, t0), buildAt(t, t0.Add(6*time.Hour))
	reg := registrytest.New(t, registrytest.Options{})
	rg := newRig(t, ep(reg))
	ctx := testsupport.Context(t)
	for _, b := range []dbwiretest.Blob{b1, b2} {
		publish(reg, b)
		if _, err := rg.m.Refresh(ctx, 2); err != nil {
			t.Fatal(err)
		}
	}

	// A crash left a part for a newer blob and a blob nobody names.
	orphan := strings.Repeat("e", 64) + ".tar.gz"
	crashed := strings.Repeat("f", 64) + ".tar.gz.part"
	for _, name := range []string{orphan, crashed} {
		if err := os.WriteFile(filepath.Join(rg.dir, "2", name), []byte("half"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got, ok := rg.m.Latest(2); !ok || got.Digest != b2.Digest {
		t.Fatalf("Latest with a leftover part = %+v, %v; want the promoted blob", got, ok)
	}
	if _, err := rg.m.Open(2, "sha256:"+strings.Repeat("f", 64)); !errors.Is(err, ErrNotServed) {
		t.Fatalf("Open of a digest that is only a .part = %v, want ErrNotServed", err)
	}

	if err := rg.m.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	want := []string{fileOf(b1), fileOf(b2)}
	sort.Strings(want)
	if got := blobFiles(t, rg, 2); !slices.Equal(got, want) {
		t.Fatalf("after Sweep the directory holds %v, want the promoted and the previous blob %v", got, want)
	}
	if f, err := rg.m.Open(2, b2.Digest); err != nil {
		t.Fatal(err)
	} else {
		_ = f.Close()
	}
}

// promoteFirst promotes b1 through f and then makes f serve b2 in the given mode, ready for a refresh that fails.
func promoteFirst(t *testing.T, f *fakeUpstream, b1 dbwiretest.Blob) *rig {
	t.Helper()
	f.serveBlob(b1)
	rg := newRig(t, f.endpoint())
	if out, err := rg.m.Refresh(testsupport.Context(t), 2); err != nil || out.State != OutcomePromoted {
		t.Fatalf("first refresh = %+v, %v", out, err)
	}
	return rg
}

func requirePreviousStays(t *testing.T, rg *rig, b1 dbwiretest.Blob, code string) {
	t.Helper()
	row := mustRow(t, rg, 2)
	if row.Digest != b1.Digest || !row.BuiltAt.Equal(b1.UpdatedAt) || row.LastErrorCode != code {
		t.Fatalf("row = %+v, want the first blob still promoted with %s recorded", row, code)
	}
	if got := blobFiles(t, rg, 2); !slices.Equal(got, []string{fileOf(b1)}) {
		t.Fatalf("the directory holds %v, want the first blob alone and no .part", got)
	}
	if b, ok := rg.m.Latest(2); !ok || b.Digest != b1.Digest {
		t.Fatalf("Latest = %+v, %v; want the first blob", b, ok)
	}
	f, err := rg.m.Open(2, b1.Digest)
	if err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, f); !bytes.Equal(got, b1.Bytes) {
		t.Fatal("the promoted blob's bytes changed")
	}
}

func TestRefreshCutBlobKeepsThePreviousDB(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	b1, b2 := buildAt(t, t0), buildAt(t, t0.Add(6*time.Hour))
	f := newFakeUpstream(t)
	rg := promoteFirst(t, f, b1)

	f.serveBlob(b2)
	f.setMode(true, false)
	out, err := rg.m.Refresh(testsupport.Context(t), 2)
	if err != nil {
		t.Fatal(err)
	}
	// A connection cut mid-blob is a fetch failure of the upstream, not a verdict on the artifact (A-WR-03).
	if out.State != OutcomeFailed || out.Code != dbwire.ErrFetchFailed {
		t.Fatalf("outcome = %+v, want failed fetch_failed", out)
	}
	if !strings.Contains(out.Detail, "stopped at") {
		t.Fatalf("detail %q does not say where the blob stopped", out.Detail)
	}
	requirePreviousStays(t, rg, b1, dbwire.ErrFetchFailed)
}

// D-14: a registry that drops the connection part way through the blob does not end the walk; the next upstream is
// tried and serves the DB (A-WR-03).
func TestRefreshCutBlobFallsBackToTheNextUpstream(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	b := buildAt(t, t0)
	first := newFakeUpstream(t)
	first.serveBlob(b)
	first.setMode(true, false)
	second := registrytest.New(t, registrytest.Options{})
	publish(second, b)
	rg := newRig(t, first.endpoint(), ep(second))

	out, err := rg.m.Refresh(testsupport.Context(t), 2)
	if err != nil {
		t.Fatal(err)
	}
	if out.State != OutcomePromoted || out.Ref != upstreamRef(ep(second)) || out.Digest != b.Digest {
		t.Fatalf("outcome = %+v, want promoted from the second upstream", out)
	}
	if first.blobGets.Load() == 0 {
		t.Fatal("the first upstream was never asked for the blob, so the cut was not exercised")
	}
	row := mustRow(t, rg, 2)
	if row.Digest != b.Digest || row.LastErrorCode != "" || row.ConsecutiveFailures != 0 {
		t.Fatalf("row = %+v, want the blob promoted with no failure recorded", row)
	}
	if got := blobFiles(t, rg, 2); !slices.Equal(got, []string{fileOf(b)}) {
		t.Fatalf("the directory holds %v, want the one blob and no .part", got)
	}
}

// A blob that arrives whole but is not a valid artifact is the artifact's fault: the walk ends there and the
// fallback is not asked, as before (A-WR-03).
func TestRefreshBadLayoutBlobStillEndsTheWalk(t *testing.T) {
	good := dbwiretest.FixtureBlob(t)
	first := registrytest.New(t, registrytest.Options{})
	second := registrytest.New(t, registrytest.Options{})
	// The first upstream serves a whole blob with a third file in the tar, which verifies as bad_layout.
	bad := dbwiretest.BuildBlob(t, dbwiretest.Options{Extra: "extra.txt"})
	publish(first, bad)
	publish(second, good)
	rg := newRig(t, ep(first), ep(second))

	out, err := rg.m.Refresh(testsupport.Context(t), good.Schema)
	if err != nil {
		t.Fatal(err)
	}
	if out.State != OutcomeFailed || out.Code != dbwire.ErrBadLayout {
		t.Fatalf("outcome = %+v, want failed bad_layout", out)
	}
	if second.Heads()+second.Gets() != 0 {
		t.Fatal("the second upstream was asked although the first served a bad artifact")
	}
}

func TestRefreshStoppedServerKeepsThePreviousDB(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	b1, b2 := buildAt(t, t0), buildAt(t, t0.Add(6*time.Hour))
	f := newFakeUpstream(t)
	rg := promoteFirst(t, f, b1)
	base, stop := context.WithCancel(context.Background())
	rg.m.Base = base
	t.Cleanup(stop)

	f.serveBlob(b2)
	f.setMode(false, true)
	type result struct {
		out Outcome
		err error
	}
	res := make(chan result, 1)
	go func() {
		out, err := rg.m.Refresh(testsupport.Context(t), 2)
		res <- result{out, err}
	}()
	testsupport.Await(t, "the download to reach its held half way", f.reached)
	stop() // the server stops with the blob half written
	r := testsupport.Await(t, "the refresh to end after the stop", res)
	if r.err != nil {
		t.Fatal(r.err)
	}
	if r.out.State != OutcomeFailed || r.out.Code != dbwire.ErrFetchFailed {
		t.Fatalf("outcome = %+v, want failed fetch_failed", r.out)
	}
	rg.m.Wait()
	requirePreviousStays(t, rg, b1, dbwire.ErrFetchFailed)
}

// heldRefresh starts a refresh of a blob the fake holds half way, with a join signal wired, and waits until the
// download is under way.
func heldRefresh(t *testing.T) (rg *rig, f *fakeUpstream, b dbwiretest.Blob, joined chan int) {
	t.Helper()
	b = dbwiretest.FixtureBlob(t)
	f = newFakeUpstream(t)
	f.serveBlob(b)
	f.setMode(false, true)
	rg = newRig(t, f.endpoint())
	joined = make(chan int, 4)
	rg.m.onJoin = func(schema int) { joined <- schema }
	return rg, f, b, joined
}

type refreshResult struct {
	out Outcome
	err error
}

func startRefresh(ctx context.Context, m *Mirror) chan refreshResult {
	ch := make(chan refreshResult, 1)
	go func() {
		out, err := m.Refresh(ctx, 2)
		ch <- refreshResult{out, err}
	}()
	return ch
}

func TestRefreshJoinsTheRunningRefreshInsteadOfStartingAnother(t *testing.T) {
	rg, f, b, joined := heldRefresh(t)
	first := startRefresh(testsupport.Context(t), rg.m)
	testsupport.Await(t, "the first download to reach its held half way", f.reached)
	second := startRefresh(testsupport.Context(t), rg.m)
	testsupport.Await(t, "the second caller to join", joined)

	// A Sweep during the fetch must leave the live .part alone.
	if err := rg.m.Sweep(testsupport.Context(t)); err != nil {
		t.Fatal(err)
	}
	if got := blobFiles(t, rg, 2); len(got) != 1 || !strings.HasSuffix(got[0], ".part") {
		t.Fatalf("the directory holds %v during the fetch, want its one .part", got)
	}
	close(f.release)

	r1 := testsupport.Await(t, "the first caller's outcome", first)
	r2 := testsupport.Await(t, "the second caller's outcome", second)
	if r1.err != nil || r2.err != nil {
		t.Fatalf("errors: %v, %v", r1.err, r2.err)
	}
	if r1.out.State != OutcomePromoted || r2.out.State != OutcomePromoted || r1.out.Digest != b.Digest || r2.out.Digest != b.Digest {
		t.Fatalf("outcomes = %+v and %+v, want both the one promotion", r1.out, r2.out)
	}
	if r1.out.Joined || !r2.out.Joined {
		t.Fatalf("Joined = %v and %v, want false for the one that started it and true for the other", r1.out.Joined, r2.out.Joined)
	}
	if n := f.blobGets.Load(); n != 1 {
		t.Fatalf("blob GETs = %d, want 1 for two callers", n)
	}
}

func TestRefreshCancellingACallerNeverAbortsTheSharedFetch(t *testing.T) {
	rg, f, b, joined := heldRefresh(t)
	ctxA, cancelA := context.WithCancel(testsupport.Context(t))
	first := startRefresh(ctxA, rg.m)
	testsupport.Await(t, "the download to reach its held half way", f.reached)
	second := startRefresh(testsupport.Context(t), rg.m)
	testsupport.Await(t, "the second caller to join", joined)

	cancelA()
	r1 := testsupport.Await(t, "the cancelled caller to return", first)
	if !errors.Is(r1.err, context.Canceled) {
		t.Fatalf("the cancelled caller got %v, want context.Canceled", r1.err)
	}
	// The fetch is still held half way; the other caller is still waiting on it.
	select {
	case r := <-second:
		t.Fatalf("the second caller returned %+v although the fetch is held", r)
	default:
	}
	close(f.release)
	r2 := testsupport.Await(t, "the second caller's outcome", second)
	if r2.err != nil || r2.out.State != OutcomePromoted || r2.out.Digest != b.Digest || !r2.out.Joined {
		t.Fatalf("second caller = %+v, %v; want the promotion, joined", r2.out, r2.err)
	}
}

func TestRefreshWithEveryCallerGoneStillPromotes(t *testing.T) {
	rg, f, b, _ := heldRefresh(t)
	ctx, cancel := context.WithCancel(testsupport.Context(t))
	only := startRefresh(ctx, rg.m)
	testsupport.Await(t, "the download to reach its held half way", f.reached)
	cancel()
	if r := testsupport.Await(t, "the caller to return", only); !errors.Is(r.err, context.Canceled) {
		t.Fatalf("the caller got %v, want context.Canceled", r.err)
	}
	close(f.release)
	rg.m.Wait()
	if got, ok := rg.m.Latest(2); !ok || got.Digest != b.Digest {
		t.Fatalf("Latest = %+v, %v; the fetch should have finished without its caller", got, ok)
	}
}

// A check that finds the mirror current is a good check: it clears the last error and the failure count, so a
// recovered mirror stops reporting the failure (A-WR-02).
func TestRefreshUnchangedClearsTheLastError(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	b1 := buildAt(t, t0)
	reg := registrytest.New(t, registrytest.Options{})
	publish(reg, b1)
	rg := newRig(t, ep(reg))
	ctx := testsupport.Context(t)
	if out, err := rg.m.Refresh(ctx, 2); err != nil || out.State != OutcomePromoted {
		t.Fatalf("first refresh = %+v, %v", out, err)
	}

	// Two failed rounds, for example a wrong custom upstream that the admin has since fixed.
	for range 2 {
		if err := rg.m.Store.RecordFailure(ctx, 2, upstreamRef(ep(reg)), dbwire.ErrFetchFailed, "no route to the registry", rg.clock.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if row := mustRow(t, rg, 2); row.LastErrorCode != dbwire.ErrFetchFailed || row.ConsecutiveFailures != 2 {
		t.Fatalf("row = %+v, want two recorded failures", row)
	}

	rg.clock.Advance(time.Minute)
	out, err := rg.m.Refresh(ctx, 2)
	if err != nil || out.State != OutcomeUnchanged {
		t.Fatalf("second refresh = %+v, %v, want unchanged", out, err)
	}
	row := mustRow(t, rg, 2)
	if row.LastErrorCode != "" || row.LastErrorDetail != "" || row.ConsecutiveFailures != 0 {
		t.Fatalf("row = %+v, want the error and the failure count cleared by the good check", row)
	}
	if row.Digest != b1.Digest || !row.LastCheckAt.Equal(rg.clock.Now()) {
		t.Fatalf("row = %+v, want the same DB and the new check time", row)
	}
}

// TestFirstFetchPending: the scan service waits for the mirror's first DB only while it is on its way, a refresh
// is running or the schema was never checked. A check that found nothing usable means no DB is coming before a
// later round, so a scan must not wait for one. Found by the v0.3.0 scan check on main's :edge images.
func TestFirstFetchPending(t *testing.T) {
	ctx := context.Background()
	rg := newRig(t)
	at := rg.clock.Now()

	if !rg.m.FirstFetchPending(2) {
		t.Error("a schema with no state row reads as not pending, want pending: its first round is to come")
	}
	if err := rg.ss.Ensure(ctx, 2); err != nil {
		t.Fatal(err)
	}
	if !rg.m.FirstFetchPending(2) {
		t.Error("a schema never checked reads as not pending, want pending")
	}

	if err := rg.ss.Ensure(ctx, 3); err != nil {
		t.Fatal(err)
	}
	if err := rg.ss.RecordFailure(ctx, 3, "ref", dbwire.ErrFetchFailed, "no route", at); err != nil {
		t.Fatal(err)
	}
	if rg.m.FirstFetchPending(3) {
		t.Error("a schema whose first fetch failed reads as pending, want not pending: no DB is coming")
	}
	rg.m.mu.Lock()
	rg.m.calls = map[int]*call{3: {done: make(chan struct{})}}
	rg.m.mu.Unlock()
	if !rg.m.FirstFetchPending(3) {
		t.Error("a schema with a refresh running reads as not pending, want pending")
	}
	rg.m.mu.Lock()
	rg.m.calls = nil
	rg.m.mu.Unlock()

	if err := rg.ss.Ensure(ctx, 4); err != nil {
		t.Fatal(err)
	}
	if err := rg.ss.RecordCheck(ctx, 4, "ref", "sha256:"+strings.Repeat("a", 64), at); err != nil {
		t.Fatal(err)
	}
	if rg.m.FirstFetchPending(4) {
		t.Error("a schema checked with nothing promoted reads as pending, want not pending")
	}

	if err := rg.ss.RecordPromotion(ctx, 2, Promotion{
		Digest: "sha256:" + strings.Repeat("b", 64), Size: 1, SHA256: strings.Repeat("b", 64), BuiltAt: at, FetchedAt: at, CheckedAt: at,
	}); err != nil {
		t.Fatal(err)
	}
	if rg.m.FirstFetchPending(2) {
		t.Error("a schema the mirror holds a DB of reads as pending, want not pending")
	}
}
