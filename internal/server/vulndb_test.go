// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"log/slog"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/registry"
	"github.com/ianglennon/tierplan/internal/registry/registrytest"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/internal/tunnel/tunneltest"
	"github.com/ianglennon/tierplan/internal/vault"
	"github.com/ianglennon/tierplan/internal/vulndb"
	"github.com/ianglennon/tierplan/proto/dbwire"
	"github.com/ianglennon/tierplan/proto/dbwire/dbwiretest"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
)

// scanOn answers "on" for every environment, as the scan setting of phase 32 will for one that has scanning
// switched on.
type scanOn struct{}

func (scanOn) ScanSetting(string) tunnel.ScanSetting { return tunnel.ScanSettingOn }

// fixtureDBLimits lets the 64 KiB fixture DB through; the production floor is 0.5 GiB.
var fixtureDBLimits = dbwire.Limits{MinUnpacked: 0, MaxUnpacked: 1 << 20}

// TestServerMirrorsAndOffersTheDB runs the server's DB path without Docker: an admin's refresh now fills the mirror
// from a registry that asks for a stored sign-in, and an agent that connects with no DB is offered exactly what was
// mirrored. The full server with a real agent is plan 31-21.
func TestServerMirrorsAndOffersTheDB(t *testing.T) {
	blob := dbwiretest.FixtureBlob(t)
	st := storetest.New(t)
	ctx := testsupport.Context(t)

	// The registry asks for a sign-in; the instance credential for its host carries the registry's certificate.
	reg := registrytest.New(t, registrytest.Options{User: "mirror", Password: "s3cret"})
	reg.SetTag("aquasecurity/trivy-db", "2", registrytest.Artifact(vulndb.ArtifactMediaType, blob.Bytes))
	v, err := vault.New(make([]byte, 32), "test")
	if err != nil {
		t.Fatal(err)
	}
	caPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: reg.Certificate().Raw}))
	if _, err := registry.NewStore(st, v, nil).Create(ctx, registry.CreateInput{
		Name: "mirror-upstream", Type: registry.TypeGeneric, Host: reg.Host(), Username: "mirror", Secret: "s3cret", CAPEM: caPEM,
	}, "admin-1", nil); err != nil {
		t.Fatal(err)
	}
	settings := vulndb.DefaultSettings()
	settings.Upstream = reg.Host() + "/aquasecurity/trivy-db"
	if err := vulndb.SaveSettings(ctx, st.Q, settings); err != nil {
		t.Fatal(err)
	}

	var vdb *vulnDB
	srv := tunneltest.Start(t, tunneltest.Options{Store: st, Configure: func(h *tunnel.Hub) *tunnel.Hub {
		h = h.WithTiming(10*time.Second, 30*time.Second).WithScanSetting(scanOn{})
		vdb = buildVulnDB(ctx, st, filepath.Join(t.TempDir(), "data"), reg.EgressPolicy(), registry.NewResolver(registry.NewStore(st, v, nil)), h,
			VulnDBOptions{Limits: fixtureDBLimits}, slog.New(slog.DiscardHandler))
		// After the hub has closed and before the database does: no fetch or note outlives the test.
		t.Cleanup(vdb.mirror.Wait)
		return h
	}})
	ended := make(chan []vulndb.Outcome, 4)
	vdb.sched.Ended = func(o []vulndb.Outcome) { ended <- o }

	running, err := vdb.sched.RefreshNow(ctx)
	if err != nil || running {
		t.Fatalf("RefreshNow = %v, %v, want a round started", running, err)
	}
	outcomes := testsupport.Await(t, "the refresh round to end", ended)
	if len(outcomes) != 1 || outcomes[0].State != vulndb.OutcomePromoted || outcomes[0].Digest != blob.Digest {
		t.Fatalf("the round's outcomes = %+v, want the fixture promoted", outcomes)
	}
	if b, ok := vdb.source.Latest(blob.Schema); !ok || b.Digest != blob.Digest || b.Size != blob.Size {
		t.Fatalf("the hub's source offers %+v, %v, want the fixture", b, ok)
	}

	// An agent that reads schema 2 and holds no DB connects and is offered the mirrored blob.
	facts := &wire.ScanFacts{
		V: wire.ScanProtoVersion, Scanner: "trivy", ScannerVersion: "0.76.2", DB: wire.ScanDBAbsent, DBSyncSchema: blob.Schema,
		State: wire.ScanStateIdle, Container: true, Volume: true,
	}
	env := srv.NewEnvironment(t, "Production")
	c := srv.Dial(t, tunneltest.Agent{Token: env.Token, Scan: facts})
	if c.Welcome == nil {
		t.Fatalf("enrol was refused: %+v", c.Refuse)
	}
	received := make(chan []byte, 1)
	c.AnswerDB(t, tunneltest.DBPeer{Installed: func(o dbwire.Offer, b []byte) dbwire.Installed {
		received <- append([]byte(nil), b...)
		built := o.BuiltAt
		return dbwire.Installed{Schema: o.Schema, BuiltAt: &built}
	}})
	s, err := srv.Hub.AwaitSession(ctx, c.Identity.AgentID, func(s *tunnel.Session) bool { return s != nil })
	if err != nil {
		t.Fatal(err)
	}
	_ = c.OpenControl(t)

	if got := testsupport.Await(t, "the agent to receive the DB", received); !bytes.Equal(got, blob.Bytes) {
		t.Fatalf("the agent received %d bytes that are not the %d of the fixture", len(got), len(blob.Bytes))
	}
	actx, cancel := context.WithCancel(ctx)
	defer cancel()
	a, err := s.AwaitDB(actx, func(a tunnel.AgentDB) bool { return a.State == tunnel.DBStateCurrent })
	if err != nil {
		t.Fatalf("the DB view never became current (last %+v): %v", a, err)
	}
	if views := srv.Hub.DBViews(s.EnvID); len(views) != 1 || views[0].State != tunnel.DBStateCurrent || views[0].AgentID != s.AgentID {
		t.Fatalf("DBViews = %+v, want the one agent current", views)
	}
}

// A read of the settings that fails does not lift the ceiling the operator set: the hub keeps the last settings it
// read, and falls back to the defaults (the zero value) only before the first good read (B-WR-05).
func TestTransferSettingsKeepTheLastGoodOnAReadError(t *testing.T) {
	t.Parallel()
	var fail bool
	var mu sync.Mutex
	read := func(context.Context) (vulndb.Settings, error) {
		mu.Lock()
		defer mu.Unlock()
		if fail {
			return vulndb.Settings{}, errors.New("database is locked")
		}
		return vulndb.Settings{RateCeiling: 256 << 10, Concurrency: 3}, nil
	}
	get := transferSettings(t.Context(), read, slog.New(slog.DiscardHandler))
	want := tunnel.DBSyncSettings{Ceiling: 256 << 10, Concurrency: 3, MinBehind: tunnel.DefaultDBMinBehind}

	mu.Lock()
	fail = true
	mu.Unlock()
	if got := get(); got != (tunnel.DBSyncSettings{}) {
		t.Fatalf("a failed read before any good one gave %+v, want the zero value (the hub's defaults)", got)
	}
	mu.Lock()
	fail = false
	mu.Unlock()
	if got := get(); got != want {
		t.Fatalf("a good read gave %+v, want %+v", got, want)
	}
	mu.Lock()
	fail = true
	mu.Unlock()
	if got := get(); got != want {
		t.Errorf("a failed read after a good one gave %+v, want the last good %+v", got, want)
	}
}
