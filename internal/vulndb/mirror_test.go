// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulndb_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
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

// rig is a Mirror over a fresh store and directory, wired to the registries a test lists.
type rig struct {
	m     *vulndb.Mirror
	ss    *vulndb.StateStore
	dir   string
	clock *clock
	// settings is what the Settings func answers; a test sets Upstream on it.
	mu       sync.Mutex
	settings vulndb.Settings
}

func (r *rig) setUpstream(u string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.settings.Upstream = u
}

// clientsFor answers a repository reference with a client for the registry whose host it names, anonymous
// unless creds holds a login for that host.
func clientsFor(regs map[string]*registrytest.Registry, creds map[string]registry.HostOptions) func(context.Context, string) (*registry.Client, error) {
	return func(_ context.Context, repo string) (*registry.Client, error) {
		host, _, _ := strings.Cut(repo, "/")
		r, ok := regs[host]
		if !ok {
			return registry.NewMirrorClient(registry.HostOptions{Host: host}, registry.NewEgressPolicy(nil), "test",
				slog.New(slog.NewTextHandler(io.Discard, nil))), nil
		}
		o := registry.HostOptions{Host: host}
		if c, ok := creds[host]; ok {
			o = c
		}
		return registry.NewMirrorClient(o, r.EgressPolicy(), "test", slog.New(slog.NewTextHandler(io.Discard, nil))), nil
	}
}

// newRig builds a Mirror whose default upstream list is the given registries' trivy-db repositories, in order.
func newRig(t *testing.T, regs ...*registrytest.Registry) *rig {
	t.Helper()
	hosts := map[string]*registrytest.Registry{}
	var defaults []string
	for _, r := range regs {
		hosts[r.Host()] = r
		defaults = append(defaults, r.Host()+"/"+trivyRepoPath)
	}
	rg := &rig{ss: nil, dir: t.TempDir(), clock: newClock(), settings: vulndb.DefaultSettings()}
	rg.ss = vulndb.NewStateStore(storetest.New(t), rg.clock.Now)
	base, cancel := context.WithCancel(context.Background())
	rg.m = &vulndb.Mirror{
		Store: rg.ss, Dir: rg.dir, Base: base,
		Clients: clientsFor(hosts, nil),
		Settings: func(context.Context) (vulndb.Settings, error) {
			rg.mu.Lock()
			defer rg.mu.Unlock()
			return rg.settings, nil
		},
		Limits: fixtureLimits, Clock: rg.clock.Now,
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		Defaults: defaults,
		Free:     func(string) (uint64, error) { return 1 << 40, nil },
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
	rg := newRig(t, reg)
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
