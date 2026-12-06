// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulndb_test

import (
	"bytes"
	"context"
	"crypto/x509"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/registry"
	"github.com/ianglennon/tierplan/internal/registry/registrytest"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/internal/vulndb"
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
	m     *vulndb.Mirror
	ss    *vulndb.StateStore
	dir   string
	clock *clock
	// mu guards settings and creds, which a test may change between refreshes.
	mu       sync.Mutex
	settings vulndb.Settings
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
	rg := &rig{dir: t.TempDir(), clock: newClock(), settings: vulndb.DefaultSettings(),
		creds: map[string]registry.HostOptions{}, eps: map[string]endpoint{}}
	var defaults []string
	for _, e := range eps {
		rg.eps[e.host] = e
		defaults = append(defaults, e.host+"/"+trivyRepoPath)
	}
	rg.ss = vulndb.NewStateStore(storetest.New(t), rg.clock.Now)
	base, cancel := context.WithCancel(context.Background())
	rg.m = &vulndb.Mirror{
		Store: rg.ss, Dir: rg.dir, Base: base, Clients: rg.client,
		Settings: func(context.Context) (vulndb.Settings, error) {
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
	m := registrytest.Artifact(vulndb.ArtifactMediaType, blob.Bytes)
	r.SetTag(trivyRepoPath, "2", m)
	return m
}

func readAll(t *testing.T, f *vulndb.File) []byte {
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
	if out.State != vulndb.OutcomePromoted || out.Digest != blob.Digest {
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
	if out.State != vulndb.OutcomeUnchanged {
		t.Fatalf("second refresh = %+v, want unchanged", out)
	}
	if reg.Heads() != heads+1 || reg.Gets() != gets || reg.BlobGets() != 1 {
		t.Fatalf("second refresh made %d HEADs, %d manifest GETs, %d blob GETs; want one HEAD only",
			reg.Heads()-heads, reg.Gets()-gets, reg.BlobGets()-1)
	}
}

// The two refusal helpers for the ordering tests.

func upstreamRef(e endpoint) string { return e.host + "/" + trivyRepoPath + ":2" }

func mustRow(t *testing.T, rg *rig, schema int) vulndb.State {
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
	if out.State != vulndb.OutcomePromoted || out.Ref != upstreamRef(ep(second)) {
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
	if out.State != vulndb.OutcomePromoted || out.Ref != upstreamRef(ep(second)) {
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
	if out, err := rg.m.Refresh(ctx, blob.Schema); err != nil || out.State != vulndb.OutcomePromoted {
		t.Fatalf("first refresh = %+v, %v", out, err)
	}

	// Both upstreams now refuse: the first with a rate limit, the second has nothing under the tag.
	a.SetRateLimitAfter(0)
	out, err := rg.m.Refresh(ctx, blob.Schema)
	if err != nil {
		t.Fatal(err)
	}
	if out.State != vulndb.OutcomeFailed || out.Code != dbwire.ErrFetchFailed {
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
	if out.State != vulndb.OutcomeFailed || out.Code != dbwire.ErrFetchFailed {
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
	if out.State != vulndb.OutcomePromoted || out.Ref != upstreamRef(ep(private)) {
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
	if out, err := rg.m.Refresh(ctx, blob.Schema); err != nil || out.State != vulndb.OutcomePromoted {
		t.Fatalf("first refresh = %+v, %v", out, err)
	}

	// Unchanged manifest: one HEAD and no GET of any kind.
	heads, gets, blobs := reg.Heads(), reg.Gets(), reg.BlobGets()
	rg.clock.Advance(time.Hour)
	out, err := rg.m.Refresh(ctx, blob.Schema)
	if err != nil || out.State != vulndb.OutcomeUnchanged {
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
	moved := registrytest.ArtifactNoted(vulndb.ArtifactMediaType, "republished", blob.Bytes)
	reg.SetTag(trivyRepoPath, "2", moved)
	heads, gets, blobs = reg.Heads(), reg.Gets(), reg.BlobGets()
	out, err = rg.m.Refresh(ctx, blob.Schema)
	if err != nil || out.State != vulndb.OutcomeUnchanged {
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
	if out.State != vulndb.OutcomeFailed || out.Code != dbwire.ErrWrongSchema {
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
		"two layers":         registrytest.ArtifactLayers(vulndb.ArtifactMediaType, blob.Bytes, other),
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
			if out.State != vulndb.OutcomeFailed || out.Code != dbwire.ErrBadLayout {
				t.Fatalf("outcome = %+v, want failed bad_layout", out)
			}
			if reg.BlobGets() != 0 {
				t.Fatalf("blob GETs = %d, want none for a refused layout", reg.BlobGets())
			}
		})
	}
}
