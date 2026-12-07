// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"encoding/pem"
	"log/slog"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/janitor"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/registry"
	"github.com/ianglennon/tierplan/internal/registry/registrytest"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/internal/tunnel/tunneltest"
	"github.com/ianglennon/tierplan/internal/vault"
	"github.com/ianglennon/tierplan/internal/vulndb"
	"github.com/ianglennon/tierplan/internal/vulnscan"
	"github.com/ianglennon/tierplan/proto/dbwire"
	"github.com/ianglennon/tierplan/proto/dbwire/dbwiretest"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
)

// holderList is the holders of each environment, as a test says them.
type holderList struct {
	mu    sync.Mutex
	byEnv map[string][]vulnscan.Holder
}

func (h *holderList) Holders(_ context.Context, envID string) ([]vulnscan.Holder, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.byEnv[envID]), nil
}

func (h *holderList) set(envID string, hs ...vulnscan.Holder) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.byEnv == nil {
		h.byEnv = map[string][]vulnscan.Holder{}
	}
	h.byEnv[envID] = hs
}

// scanRig is the scan service built over a real tunnel hub, a real store and a real DB mirror, as the server wires
// them, with the loops not started: a test starts what it needs.
type scanRig struct {
	srv     *tunneltest.Server
	st      *store.Store
	policy  *vulnscan.PolicyStore
	cache   *vulnscan.PolicyCache
	vdb     *vulnDB
	vs      *vulnScan
	aud     *audit.Writer
	jobs    *jobs.Hub
	holders *holderList
	reg     *registrytest.Registry
}

// atOnce is a promotion timer that offers a DB as soon as the hub asks, so a test waits on the offer, not on a delay.
func atOnce(_ time.Duration, f func()) func() bool {
	t := time.AfterFunc(0, f)
	return t.Stop
}

// newScanRig builds the rig. The registry asks for a sign-in the way the mirror's upstream does and holds no tag, so a
// mirror round fails at once and fetches nothing from the internet, until a test sets a tag. clk is the clock of the
// scan service's loops; nil means the wall clock.
func newScanRig(t *testing.T, clk stackops.Clock) *scanRig {
	t.Helper()
	ctx := testsupport.Context(t)
	log := slog.New(slog.DiscardHandler)
	st := storetest.New(t)
	rig := &scanRig{st: st, holders: &holderList{}}

	rig.reg = registrytest.New(t, registrytest.Options{User: "mirror", Password: "s3cret"})
	v, err := vault.New(make([]byte, 32), "test")
	if err != nil {
		t.Fatal(err)
	}
	caPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rig.reg.Certificate().Raw}))
	if _, err := registry.NewStore(st, v, nil).Create(ctx, registry.CreateInput{
		Name: "mirror-upstream", Type: registry.TypeGeneric, Host: rig.reg.Host(), Username: "mirror", Secret: "s3cret", CAPEM: caPEM,
	}, "admin-1", nil); err != nil {
		t.Fatal(err)
	}
	settings := vulndb.DefaultSettings()
	settings.Upstream = rig.reg.Host() + "/aquasecurity/trivy-db"
	if err := vulndb.SaveSettings(ctx, st.Q, settings); err != nil {
		t.Fatal(err)
	}

	rig.policy, rig.cache, err = buildVulnScanPolicy(ctx, st, log)
	if err != nil {
		t.Fatal(err)
	}
	rig.srv = tunneltest.Start(t, tunneltest.Options{Store: st, Configure: func(h *tunnel.Hub) *tunnel.Hub {
		h = h.WithTiming(10*time.Second, 30*time.Second).WithScanSetting(rig.cache)
		rig.vdb = buildVulnDB(ctx, st, filepath.Join(t.TempDir(), "data"), rig.reg.EgressPolicy(), registry.NewResolver(registry.NewStore(st, v, nil)), h,
			VulnDBOptions{Limits: fixtureDBLimits, Timer: atOnce, Rand: func(int64) int64 { return 0 }}, log)
		// After the hub has closed and before the database does: no fetch or note outlives the test.
		t.Cleanup(rig.vdb.mirror.Wait)
		return h
	}})
	rig.aud = audit.NewWriter(st, rig.srv.Vault, log, nil)
	rig.jobs = jobs.New(jobs.Options{})
	t.Cleanup(rig.jobs.Close)
	rig.vs = buildVulnScan(vulnScanInputs{
		Store: st, Hub: rig.srv.Hub, Holders: rig.holders, Jobs: rig.jobs, Audit: rig.aud, Policy: rig.cache,
		Mirror: rig.vdb.built, Clock: clk, Log: log,
	})
	return rig
}

// startLoops runs the scan service's loops until the test ends, as the server does, and waits for them to stop.
func (r *scanRig) startLoops(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	r.vs.start(ctx, func(f func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f()
		}()
	})
	t.Cleanup(func() {
		cancel()
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		testsupport.Await(t, "the scan loops to stop", done)
	})
}

// scanFacts are the facts of an agent that can scan, holds a scanner and has no DB yet.
func scanFacts(schema int) *wire.ScanFacts {
	return &wire.ScanFacts{
		V: wire.ScanProtoVersion, Scanner: "trivy", ScannerVersion: "0.76.2", DB: wire.ScanDBAbsent, DBSyncSchema: schema,
		State: wire.ScanStateIdle, Container: true, Volume: true,
	}
}

// scanNode enrols an agent of env with the scan facts.
func (r *scanRig) scanNode(t *testing.T, env tunneltest.Environment, facts *wire.ScanFacts) *tunneltest.Conn {
	t.Helper()
	c := r.srv.Dial(t, tunneltest.Agent{Token: env.Token, Scan: facts})
	if c.Welcome == nil {
		t.Fatalf("enrol was refused: %+v (err %v)", c.Refuse, c.Err)
	}
	r.srv.Events.WaitLen(t, 1)
	return c
}

// setEnvScan turns scanning on or off for one environment in the policy and runs the change hook the API runs after
// a committed write.
func (r *scanRig) setEnvScan(t *testing.T, envID string, on bool) {
	t.Helper()
	ctx := testsupport.Context(t)
	cur, version, err := r.policy.Env(ctx, envID)
	if err != nil {
		t.Fatal(err)
	}
	cur.Enabled = &on
	if _, err := r.policy.SetEnv(ctx, r.st.Q, envID, cur, version, "tester", time.Now()); err != nil {
		t.Fatalf("save the policy of %s: %v", envID, err)
	}
	r.vs.changed(ctx)
}

func TestChainPromote(t *testing.T) {
	t.Parallel()
	var got []string
	record := func(name string) func(int) {
		return func(schema int) { got = append(got, name+":"+string(rune('0'+schema))) }
	}
	chainPromote(record("a"), nil, record("b"))(2)
	if want := []string{"a:2", "b:2"}; !slices.Equal(got, want) {
		t.Fatalf("the chain called %v, want %v", got, want)
	}
}

// Pitfall 8, FIND-04 (adjacency): a promotion of the schema an agent reads both offers that agent the new DB and wakes the
// re-match loop. The agent is connected before there is a DB, so only the promotion can have offered it one.
func TestVulnScanPromoteChain(t *testing.T) {
	blob := dbwiretest.FixtureBlob(t)
	rig := newScanRig(t, nil)
	rig.reg.SetTag("aquasecurity/trivy-db", "2", registrytest.Artifact(vulndb.ArtifactMediaType, blob.Bytes))
	env := rig.srv.NewEnvironment(t, "Production")
	rig.setEnvScan(t, env.ID, true)
	rig.vs.wire(vulnScanWiring{Mirror: rig.vdb.mirror})
	rematched := make(chan struct{}, 4)
	rig.vs.rematch.Ended = func() { rematched <- struct{}{} }
	rig.startLoops(t)

	c := rig.scanNode(t, env, scanFacts(blob.Schema))
	received := make(chan []byte, 1)
	c.AnswerDB(t, tunneltest.DBPeer{Installed: func(o dbwire.Offer, b []byte) dbwire.Installed {
		received <- append([]byte(nil), b...)
		built := o.BuiltAt
		return dbwire.Installed{Schema: o.Schema, BuiltAt: &built}
	}})
	_ = c.OpenControl(t)

	ended := make(chan []vulndb.Outcome, 4)
	rig.vdb.sched.Ended = func(o []vulndb.Outcome) { ended <- o }
	if running, err := rig.vdb.sched.RefreshNow(testsupport.Context(t)); err != nil || running {
		t.Fatalf("RefreshNow = %v, %v, want a round started", running, err)
	}
	if o := testsupport.Await(t, "the refresh round to end", ended); len(o) != 1 || o[0].State != vulndb.OutcomePromoted {
		t.Fatalf("the round's outcomes = %+v, want the fixture promoted", o)
	}
	testsupport.Await(t, "the agent to be offered the promoted DB", received)
	testsupport.Await(t, "the re-match loop to be woken by the promotion", rematched)
}

// D-03: revoking an enrolled agent through agents.Service marks what it produced once, through the hook the wiring set.
func TestVulnScanRevokeHookWired(t *testing.T) {
	rig := newScanRig(t, nil)
	env := rig.srv.NewEnvironment(t, "Production")
	rig.vs.wire(vulnScanWiring{Agents: rig.srv.Svc})
	done := make(chan struct{}, 1)
	rig.vs.revoker.Done = func() { done <- struct{}{} }

	c := rig.scanNode(t, env, scanFacts(2))
	actor := audit.Actor{Type: audit.ActorUser, ID: "u-admin", Name: "admin"}
	if err := rig.srv.Svc.Revoke(testsupport.Context(t), actor, env.ID, c.Identity.AgentID, "decommissioned", "203.0.113.5", "test"); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	testsupport.Await(t, "the revoke follower to finish", done)
	var n int
	if err := rig.st.Read.QueryRow(`SELECT count(*) FROM audit_log WHERE action = ? AND target_id = ?`,
		audit.ActionVulnResultSourceRevoked, c.Identity.AgentID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("the revoke wrote %d %s rows, want 1", n, audit.ActionVulnResultSourceRevoked)
	}
}

// D-21: the janitor's set of images under export is the scan service's.
func TestVulnScanJanitorExporting(t *testing.T) {
	t.Parallel()
	vs := buildVulnScan(vulnScanInputs{Store: storetest.New(t), Log: slog.New(slog.DiscardHandler)})
	runner := &janitor.Runner{}
	vs.wire(vulnScanWiring{Janitor: runner})
	if runner.Exporting == nil {
		t.Fatal("the janitor Runner has no set of images under export")
	}
	if runner.Exporting.Exporting("env-a", "node-1", "sha256:abc") {
		t.Fatal("an image nobody is exporting reads as exporting")
	}
	vs.service.InFlight().Add("env-a", "node-1", "sha256:abc")
	if !runner.Exporting.Exporting("env-a", "node-1", "sha256:abc") {
		t.Fatal("an image the scan service is exporting does not read as exporting through the Runner")
	}
	if runner.Exporting.Exporting("env-b", "node-1", "sha256:abc") {
		t.Fatal("the image reads as exporting in another environment")
	}
}

// stubChecker is an update checker that answers for the environments it is told.
type stubChecker struct {
	mu     sync.Mutex
	active map[string]bool
}

func (s *stubChecker) Active(envID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active[envID]
}

func (s *stubChecker) set(envID string, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == nil {
		s.active = map[string]bool{}
	}
	s.active[envID] = on
}

// D-18: an environment is busy while a janitor run of it is running in the jobs hub or an update check of it is going on.
func TestVulnScanBusy(t *testing.T) {
	t.Parallel()
	hub := jobs.New(jobs.Options{})
	t.Cleanup(hub.Close)
	checker := &stubChecker{}
	busy := busyFor(checker, hub)

	if busy("env-a") {
		t.Fatal("an environment with no job and no check is busy")
	}

	release := make(chan struct{})
	job, err := hub.Start(jobs.Spec{Kind: janitor.JobKind, EnvID: "env-a", Owner: "user:u"}, func(ctx context.Context, _ *jobs.Reporter) {
		select {
		case <-release:
		case <-ctx.Done():
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if !busy("env-a") {
		t.Error("an environment with a running janitor job is not busy")
	}
	if busy("env-b") {
		t.Error("another environment's janitor job makes this one busy")
	}
	// A job of another kind does not hold the scan pass off.
	other, err := hub.Start(jobs.Spec{Kind: "pull", EnvID: "env-b", Owner: "user:u"}, func(ctx context.Context, _ *jobs.Reporter) {
		select {
		case <-release:
		case <-ctx.Done():
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if busy("env-b") {
		t.Error("a pull makes the environment busy")
	}

	close(release)
	for _, id := range []string{job.ID, other.ID} {
		if _, err := hub.Wait(testsupport.Context(t), id); err != nil {
			t.Fatal(err)
		}
	}
	if busy("env-a") {
		t.Error("an environment whose janitor job ended is still busy")
	}

	checker.set("env-a", true)
	if !busy("env-a") {
		t.Error("an environment with an update check going on is not busy")
	}
	if busy("env-b") {
		t.Error("another environment's update check makes this one busy")
	}
}
