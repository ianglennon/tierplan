// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"encoding/pem"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/janitor"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/registry"
	"github.com/ianglennon/tierplan/internal/registry/registrytest"
	"github.com/ianglennon/tierplan/internal/schedule"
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
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
)

// holderList is the holders of each environment, as a test says them.
type holderList struct {
	mu    sync.Mutex
	byEnv map[string][]vulnscan.Holder
	// incomplete names the environments whose holder set is not a complete view (a node did not answer).
	incomplete map[string]bool
}

// HoldersComplete lists the holders and says the set is complete unless markIncomplete said otherwise: the rig's
// environments are fully online (D-16a).
func (h *holderList) HoldersComplete(ctx context.Context, envID string) ([]vulnscan.Holder, bool, error) {
	hs, err := h.Holders(ctx, envID)
	if err != nil {
		return nil, false, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return hs, !h.incomplete[envID], nil
}

func (h *holderList) markIncomplete(envID string, v bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.incomplete == nil {
		h.incomplete = map[string]bool{}
	}
	h.incomplete[envID] = v
}

// add lists one more holder of the environment.
func (h *holderList) add(envID string, hs ...vulnscan.Holder) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.byEnv == nil {
		h.byEnv = map[string][]vulnscan.Holder{}
	}
	h.byEnv[envID] = append(h.byEnv[envID], hs...)
}

// fakeFeed is the merged event feed of each environment as a test drives it: a subscription gets the rows send gives, and
// each one is announced, so a test knows the holder watch is following before it sends.
type fakeFeed struct {
	mu         sync.Mutex
	subs       map[string][]chan dockerx.EventRow
	subscribed chan string
}

func newFakeFeed() *fakeFeed {
	return &fakeFeed{subs: map[string][]chan dockerx.EventRow{}, subscribed: make(chan string, 16)}
}

// Subscribe has the signature of envs.Aggregator.EventRows.
func (f *fakeFeed) Subscribe(_ context.Context, envID string) ([]dockerx.EventRow, <-chan dockerx.EventRow, func()) {
	ch := make(chan dockerx.EventRow, 16)
	f.mu.Lock()
	f.subs[envID] = append(f.subs[envID], ch)
	f.mu.Unlock()
	select {
	case f.subscribed <- envID:
	default:
	}
	return nil, ch, func() {}
}

// send gives the row to every subscription of the environment.
func (f *fakeFeed) send(envID string, row dockerx.EventRow) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, ch := range f.subs[envID] {
		ch <- row
	}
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
	feed    *fakeFeed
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
	rig := &scanRig{st: st, holders: &holderList{}, feed: newFakeFeed()}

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
		Mirror: rig.vdb.built, Events: rig.feed.Subscribe, Clock: clk, Log: log,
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
		return func(schema int) { got = append(got, name+":"+strconv.Itoa(schema)) }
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

// D-19, D-24: an environment whose scanning turns off has its waiting items cancelled and its agents told to remove
// their scanner, through the change hook, with nothing but the policy write to start it.
func TestVulnScanOffCancelsAndReconciles(t *testing.T) {
	rig := newScanRig(t, nil)
	env := rig.srv.NewEnvironment(t, "Production")
	rig.setEnvScan(t, env.ID, true)

	c := rig.scanNode(t, env, scanFacts(2))
	offs := make(chan scanwire.ScanOff, 4)
	c.AnswerScan(t, nil, func(off scanwire.ScanOff) scanwire.ScanOffResult {
		offs <- off
		return scanwire.ScanOffResult{Removed: true}
	})
	_ = c.OpenControl(t)

	// The service is not running, so the item stays queued, as one held behind a busy agent does.
	k := vulnscan.Key{Digest: "sha256:0000000000000000000000000000000000000000000000000000000000000001", Platform: "linux/amd64"}
	outcomes := make(chan vulnscan.Outcome, 2)
	rig.vs.service.Submit(vulnscan.Request{
		Target: vulnscan.Target{Key: &k}, Scope: vulnscan.Scope(env.ID), EnvID: env.ID,
		Priority: vulnscan.PriorityOnDemand, Mode: vulnscan.ModeScan,
		Waiter: vulnscan.Waiter{EnvID: env.ID, Notify: func(e vulnscan.Event) {
			if e.Kind == vulnscan.EventOutcome {
				outcomes <- e.Outcome
			}
		}},
	})
	if n := len(rig.vs.service.Live(env.ID)); n != 1 {
		t.Fatalf("%d items are queued before the policy changes, want 1", n)
	}
	select {
	case off := <-offs:
		t.Fatalf("an agent was told to remove its scanner while scanning is on: %+v", off)
	default:
	}

	rig.setEnvScan(t, env.ID, false)

	if got := testsupport.Await(t, "the queued item's waiter to be told", outcomes); got.State != vulnscan.StateCancelled {
		t.Errorf("the waiter ended %+v, want cancelled", got)
	}
	testsupport.Await(t, "the agent to be told to remove its scanner", offs)
	if n := len(rig.vs.service.Live(env.ID)); n != 0 {
		t.Errorf("%d items are still queued after scanning was turned off, want none", n)
	}
}

// D-19: turning scanning on starts the environment's first pass within its jitter window instead of at its slot. The
// environment has a result of its own, so the slot (a half hour away) is the only other way a pass could start.
func TestVulnScanOnStartsPass(t *testing.T) {
	t0 := time.Date(2026, 12, 7, 3, 0, 0, 0, time.UTC)
	clk := newStepClock(t0)
	rig := newScanRig(t, clk)
	env := rig.srv.NewEnvironment(t, "Production")
	ctx := testsupport.Context(t)

	k := vulnscan.Key{Digest: "sha256:0000000000000000000000000000000000000000000000000000000000000002", Platform: "linux/amd64"}
	if err := rig.vs.store.Save(ctx, vulnscan.SaveInput{
		Key: k, Scope: vulnscan.Scope(env.ID), Via: vulnscan.ViaScan, ScannedAt: t0.Add(-time.Hour), DBSchema: 2, DBBuiltAt: t0.Add(-2 * time.Hour),
		Source: vulnscan.Source{EnvID: env.ID, AgentID: "agent-1", NodeID: "node-1", ScannerName: "trivy", ScannerVersion: "0.76.2"},
		Report: &scanwire.Report{V: scanwire.ReportVersion, Analysable: true, OS: &scanwire.OSInfo{Family: "debian", Name: "12.5"}},
	}); err != nil {
		t.Fatal(err)
	}

	started := make(chan string, 4)
	ended := make(chan []string, 4)
	rig.vs.periodic.Loc = time.UTC
	rig.vs.periodic.Started = func(id string) { started <- id }
	rig.vs.periodic.Ended = func(ids []string) { ended <- ids }
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		rig.vs.periodic.Run(runCtx)
	}()
	t.Cleanup(func() {
		cancel()
		testsupport.Await(t, "the scheduler to stop", done)
	})
	// The first round has looked at the environment with scanning off and is waiting for its next tick.
	clk.WaitArmed(t)

	rig.setEnvScan(t, env.ID, true)

	sched, err := schedule.ParseSchedule(vulnscan.DefaultSchedule, vulnscan.MinInterval)
	if err != nil {
		t.Fatal(err)
	}
	// One step over the jitter, and over a tick so that the scheduler looks: a first pass is due, the slot is not.
	clk.Advance(max(schedule.Jitter(env.ID, sched, t0), vulnscan.DefaultPeriodicTick))
	if got := testsupport.Await(t, "the first pass to start", started); got != env.ID {
		t.Fatalf("a pass started for %q, want %q", got, env.ID)
	}
	if got := testsupport.Await(t, "the first pass to end", ended); !slices.Equal(got, []string{env.ID}) {
		t.Fatalf("the pass ended for %v, want [%s]", got, env.ID)
	}
	if !clk.Now().Before(t0.Add(30 * time.Minute)) {
		t.Fatalf("the pass ran at %v, not before the slot at 03:30", clk.Now())
	}
}

// D-13, D-10: the caps of the instance defaults reach the queue on the next change, and are in force from boot.
func TestVulnScanCapsFollowDefaults(t *testing.T) {
	rig := newScanRig(t, nil)
	ctx := testsupport.Context(t)

	if got, want := rig.vs.service.Caps(), (vulnscan.Caps{Env: 2, Global: 4, RematchGlobal: 2}); got != want {
		t.Fatalf("the caps at boot are %+v, want the seeded defaults %+v", got, want)
	}
	d, version, err := rig.policy.Defaults(ctx)
	if err != nil {
		t.Fatal(err)
	}
	d.EnvCap, d.RematchConcurrency = 1, 1
	if _, err := rig.policy.SetDefaults(ctx, rig.st.Q, d, version, "tester", time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := rig.vs.service.Caps(); got.Env != 2 {
		t.Fatalf("the caps moved to %+v before the change hook ran", got)
	}
	rig.vs.changed(ctx)
	if got, want := rig.vs.service.Caps(), (vulnscan.Caps{Env: 1, Global: 4, RematchGlobal: 1}); got != want {
		t.Fatalf("the caps after the change are %+v, want %+v", got, want)
	}
}

// AP-04: the reload after a committed save does not follow the request. A request that was cancelled after the commit
// (the client went away) still brings the cache and the queue caps to the saved policy.
func TestVulnScanChangedSurvivesACancelledRequest(t *testing.T) {
	rig := newScanRig(t, nil)
	ctx := testsupport.Context(t)
	d, version, err := rig.policy.Defaults(ctx)
	if err != nil {
		t.Fatal(err)
	}
	d.EnvCap = 1
	if _, err := rig.policy.SetDefaults(ctx, rig.st.Q, d, version, "tester", time.Now()); err != nil {
		t.Fatal(err)
	}

	gone, cancel := context.WithCancel(ctx)
	cancel()
	rig.vs.changed(gone)
	if got := rig.vs.service.Caps().Env; got != 1 {
		t.Fatalf("the env cap after a change on a cancelled request is %d, want the saved 1", got)
	}
	if got := rig.vs.policy.Defaults().EnvCap; got != 1 {
		t.Fatalf("the cached defaults hold env cap %d, want the saved 1", got)
	}
}

// ledgerT0 is the time of the ledger tests' reconciler and scheduler clocks.
var ledgerT0 = time.Date(2026, 12, 7, 3, 0, 0, 0, time.UTC)

// ledgerRig is the scan rig with one scanning environment and the findings reconciler on a clock of its own that the test
// moves, so the coalesce timer fires when the test says and never by itself. The scan service's other loops are not
// started: a test runs the ones it needs.
type ledgerRig struct {
	*scanRig
	env     tunneltest.Environment
	clk     *stepClock
	reports chan ledgerReport
}

// ledgerReport is what the reconciler's Reconciled seam was told.
type ledgerReport struct {
	env string
	err error
}

func newLedgerRig(t *testing.T) *ledgerRig {
	t.Helper()
	rig := newScanRig(t, nil)
	l := &ledgerRig{scanRig: rig, clk: newStepClock(ledgerT0), reports: make(chan ledgerReport, 256)}
	l.env = rig.srv.NewEnvironment(t, "Production")
	rig.setEnvScan(t, l.env.ID, true)
	rig.vs.reconciler.Clock = l.clk
	rig.vs.reconciler.Reconciled = func(env string, err error) { l.reports <- ledgerReport{env, err} }
	return l
}

// closeBaseline gives the environment a marker whose baseline closed long ago, as one that has scanned for a while has.
func (l *ledgerRig) closeBaseline(t *testing.T) {
	t.Helper()
	ctx := testsupport.Context(t)
	if _, err := l.vs.alerts.EnsureMarker(ctx, l.env.ID, ledgerT0.Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := l.vs.alerts.CloseBaseline(ctx, l.env.ID, ledgerT0.Add(-47*time.Hour), envs.VulnBaselineCounts{}); err != nil {
		t.Fatal(err)
	}
}

// insertUpgradeMarker writes the marker migration 00052 writes for an environment that was already scanning.
func (l *ledgerRig) insertUpgradeMarker(t *testing.T) {
	t.Helper()
	if _, err := l.st.Write.Exec(`INSERT INTO vuln_alert_env (env_id, upgrade) VALUES (?, 1)`, l.env.ID); err != nil {
		t.Fatal(err)
	}
}

// ledgerKey is the key of the nth image of the ledger tests.
func ledgerKey(n int) vulnscan.Key {
	return vulnscan.Key{Digest: "sha256:" + strings.Repeat("0", 63) + strconv.Itoa(n), Platform: "linux/amd64"}
}

// scanHolder is a connected holder of the image k on a classic store, listed under the names and used by a running
// container, so its findings count toward the bell (D-24).
func scanHolder(envID string, k vulnscan.Key, names ...string) vulnscan.Holder {
	agent := "agent-" + k.Digest[len(k.Digest)-4:]
	return vulnscan.Holder{
		EnvID: envID, AgentID: agent, NodeID: agent, Role: "worker", Connected: true, StoreKind: dockerx.StoreKindClassic,
		InspectID: k.Digest, Platform: k.Platform, Hint: vulnscan.HintOf(k.Platform, []string{"layer-" + k.Digest}), Names: names,
		Used: true,
	}
}

// finding is a critical finding of the score.
func finding(id string, score float64) scanwire.Finding {
	return scanwire.Finding{
		ID: id, Pkg: "openssl", PkgType: "os", Installed: "3.0.1", Severity: "CRITICAL",
		CVSS: map[string]scanwire.CVSS{"nvd": {V3Score: score, V3Vector: "CVSS:3.1/AV:N"}},
	}
}

// store saves a scanned result of k in the scope with the findings, as the scan service's ingest does.
func (l *ledgerRig) store(t *testing.T, k vulnscan.Key, scope vulnscan.Scope, fs ...scanwire.Finding) {
	t.Helper()
	at := ledgerT0.Add(-time.Hour)
	if err := l.vs.store.Save(testsupport.Context(t), vulnscan.SaveInput{
		Key: k, Scope: scope, Via: vulnscan.ViaScan, ScannedAt: at, DBSchema: 2, DBBuiltAt: at.Add(-time.Hour),
		Source: vulnscan.Source{EnvID: l.env.ID, AgentID: "agent-" + k.Digest[len(k.Digest)-4:], NodeID: "node-1", ScannerName: "trivy", ScannerVersion: "0.76.2"},
		Report: &scanwire.Report{V: scanwire.ReportVersion, Analysable: true, OS: &scanwire.OSInfo{Family: "debian", Name: "12.5"}, Findings: fs},
	}); err != nil {
		t.Fatal(err)
	}
}

// hold makes the environment hold k under name and stores its scanned result in the shared scope.
func (l *ledgerRig) hold(t *testing.T, k vulnscan.Key, name string, fs ...scanwire.Finding) {
	t.Helper()
	l.holders.add(l.env.ID, scanHolder(l.env.ID, k, name))
	l.store(t, k, vulnscan.ScopeShared, fs...)
}

// runReconciler starts the reconciler and lets its opening KickAll round finish, so the test sees only the reconciles its
// own events cause (D-16a).
func (l *ledgerRig) runReconciler(t *testing.T) {
	t.Helper()
	l.startReconciler(t)
	l.coalesce(t)
}

// startReconciler runs the reconciler until the test ends and waits for it to stop.
func (l *ledgerRig) startReconciler(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.vs.reconciler.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		testsupport.Await(t, "the reconciler to stop", done)
	})
}

// awaitReconcile takes the next report and fails unless it is of the environment, reconciled without error.
func (l *ledgerRig) awaitReconcile(t *testing.T) {
	t.Helper()
	if got := testsupport.Await(t, "the reconcile of the environment", l.reports); got.env != l.env.ID || got.err != nil {
		t.Fatalf("report = %+v, want %q reconciled without error", got, l.env.ID)
	}
}

// coalesce lets the coalesce window of the kicks so far end and waits for the reconcile it starts.
func (l *ledgerRig) coalesce(t *testing.T) {
	t.Helper()
	l.clk.Tick(t, vulnscan.DefaultAlertCoalesce)
	l.awaitReconcile(t)
}

// awaitReconciles lets the coalesce window of the kicks so far end and waits for the reconciles of exactly these
// environments, in whatever order.
func (l *ledgerRig) awaitReconciles(t *testing.T, ids ...string) {
	t.Helper()
	l.clk.Tick(t, vulnscan.DefaultAlertCoalesce)
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	for range ids {
		r := testsupport.Await(t, "a reconcile of a scanning environment", l.reports)
		if r.err != nil || !want[r.env] {
			t.Fatalf("report = %+v, want a reconcile without error of one of %v", r, ids)
		}
		delete(want, r.env)
	}
}

// bell is what the bell reads for the environment now, over its 7 days, through the reconciler's read-time view.
func (l *ledgerRig) bell(t *testing.T) envs.VulnFindingFacts {
	t.Helper()
	facts, err := l.vs.findingsBellDeps().Facts(testsupport.Context(t), l.clk.Now().Add(-7*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	return facts[l.env.ID]
}

// A scan whose result is stored reaches the ledger in the running server: the service's OnStored hook kicks the
// reconciler, an environment's own result for its environment and a shared one for every scanning environment, and the
// crossing is in the bell one coalesce later (D-16).
func TestVulnScanStoredResultReachesTheLedger(t *testing.T) {
	for _, scope := range []string{"environment", "shared"} {
		t.Run(scope, func(t *testing.T) {
			l := newLedgerRig(t)
			l.closeBaseline(t)
			l.runReconciler(t)
			if nw := l.bell(t).New; len(nw) != 0 {
				t.Fatalf("bell New = %+v before anything is held, want nothing", nw)
			}

			k := ledgerKey(1)
			resultScope := vulnscan.ScopeShared
			if scope == "environment" {
				resultScope = vulnscan.Scope(l.env.ID)
			}
			l.holders.add(l.env.ID, scanHolder(l.env.ID, k, "nginx:1.27"))
			l.store(t, k, resultScope, finding("CVE-2026-0001", 9.8))
			// The hook the scan service calls after it stored the result.
			l.vs.service.OnStored(k, resultScope)
			if nw := l.bell(t).New; len(nw) != 0 {
				t.Fatalf("bell New = %+v before the coalesce timer fired, want nothing", nw)
			}
			l.coalesce(t)

			nw := l.bell(t).New
			if len(nw) != 1 || nw[0].Repository != "docker.io/library/nginx" || !nw[0].LastCrossedAt.Equal(l.clk.Now()) {
				t.Fatalf("bell New = %+v, want the nginx crossing raised at %v", nw, l.clk.Now())
			}
		})
	}
}

// D-16: a change of an environment's effective policy, here its notify threshold, kicks the reconciler for it through the
// hook the cache calls, with scanning left as it was.
func TestVulnScanPolicyChangeKicksReconciler(t *testing.T) {
	l := newLedgerRig(t)
	l.closeBaseline(t)
	l.runReconciler(t)
	ctx := testsupport.Context(t)

	cur, version, err := l.policy.Env(ctx, l.env.ID)
	if err != nil {
		t.Fatal(err)
	}
	notify := 95
	cur.NotifyMin = &notify
	if _, err := l.policy.SetEnv(ctx, l.st.Q, l.env.ID, cur, version, "tester", time.Now()); err != nil {
		t.Fatal(err)
	}
	l.vs.changed(ctx)
	l.coalesce(t)
	if !l.cache.Effective(l.env.ID).Enabled {
		t.Fatal("a threshold change turned scanning off")
	}
}

// D-16: the API's ignore routes are given the stores, and an ignore change reconciles the environment it names, or every
// scanning environment for an ignore of all environments (T-33-37 wiring).
func TestVulnScanAPIDepsCarryIgnoresAndAlerts(t *testing.T) {
	l := newLedgerRig(t)
	other := l.srv.NewEnvironment(t, "Staging")
	l.setEnvScan(t, other.ID, true)
	l.startReconciler(t)
	// The opening round reconciles both scanning environments.
	l.awaitReconciles(t, l.env.ID, other.ID)

	deps := l.vs.apiDeps(api.VulnScanDeps{})
	if deps.Ignores == nil || deps.Alerts == nil || deps.AlertsChanged == nil {
		t.Fatalf("apiDeps left Ignores %v, Alerts %v, AlertsChanged set %v; want all three", deps.Ignores, deps.Alerts, deps.AlertsChanged != nil)
	}
	if deps.Ignores != l.vs.ignores || deps.Alerts != l.vs.alerts {
		t.Fatal("the API's stores are not the ones the reconciler and the sweep read")
	}

	deps.AlertsChanged(l.env.ID)
	l.coalesce(t)

	deps.AlertsChanged("")
	l.awaitReconciles(t, l.env.ID, other.ID)
}

// D-16a for an upgraded install: the reconciler starts with a reconcile of every scanning environment, so an upgrade
// marker closes at the first complete reconcile after start with no scheduled pass, and a crossing after that is raised;
// when a node does not answer, the reconciler asks the scheduler for a first pass and the pass's end closes it.
func TestVulnScanUpgradeBaselineAtStart(t *testing.T) {
	// start runs the scheduler on a clock of its own, apart from the reconciler's, as TestVulnScanOnStartsPass does. The
	// environment has a result of its own, so a first look does not start a first pass: only the reconciler can.
	start := func(t *testing.T, incomplete bool) (l *ledgerRig, pclk *stepClock, started chan string, ended chan []string) {
		t.Helper()
		l = newLedgerRig(t)
		l.insertUpgradeMarker(t)
		if incomplete {
			l.holders.markIncomplete(l.env.ID, true)
		}
		l.hold(t, ledgerKey(1), "nginx:1.27", finding("CVE-2026-0001", 9.8))

		pclk = newStepClock(ledgerT0)
		started, ended = make(chan string, 4), make(chan []string, 4)
		l.vs.periodic.Clock, l.vs.periodic.Loc = pclk, time.UTC
		l.vs.periodic.Started = func(id string) { started <- id }
		l.vs.periodic.Ended = func(ids []string) { ended <- ids }
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			l.vs.periodic.Run(ctx)
		}()
		t.Cleanup(func() {
			cancel()
			testsupport.Await(t, "the scheduler to stop", done)
		})
		// The first look has seen the environment and its result and is waiting for its next tick.
		pclk.WaitArmed(t)
		return l, pclk, started, ended
	}
	marker := func(t *testing.T, l *ledgerRig) vulnscan.AlertMarker {
		t.Helper()
		m, ok, err := l.vs.alerts.Marker(testsupport.Context(t), l.env.ID)
		if err != nil || !ok {
			t.Fatalf("Marker = %v, %v, want a marker", ok, err)
		}
		return m
	}

	t.Run("complete", func(t *testing.T) {
		l, _, started, _ := start(t, false)
		l.runReconciler(t)

		m := marker(t, l)
		if want := (envs.VulnBaselineCounts{Critical: 1, Images: 1}); m.BaselinedAt.IsZero() || m.Baseline != want {
			t.Fatalf("marker = %+v, want the baseline closed with %+v at the first reconcile", m, want)
		}
		if nw := l.bell(t).New; len(nw) != 0 {
			t.Fatalf("bell New = %+v, want nothing: the baseline is silent", nw)
		}

		// A crossing after the close is raised although no pass has run since the upgrade.
		l.clk.Advance(time.Hour)
		redis := ledgerKey(2)
		l.hold(t, redis, "redis:7", finding("CVE-2026-0002", 9.1))
		l.vs.service.OnStored(redis, vulnscan.ScopeShared)
		l.coalesce(t)
		nw := l.bell(t).New
		if len(nw) != 1 || nw[0].Repository != "docker.io/library/redis" || !nw[0].LastCrossedAt.Equal(l.clk.Now()) {
			t.Fatalf("bell New = %+v, want the redis crossing raised now", nw)
		}
		select {
		case id := <-started:
			t.Fatalf("a pass started for %q, want none: the baseline closed without one", id)
		default:
		}
	})

	t.Run("incomplete", func(t *testing.T) {
		l, pclk, started, ended := start(t, true)
		l.runReconciler(t)

		if m := marker(t, l); !m.BaselinedAt.IsZero() {
			t.Fatalf("marker = %+v, want it still baselining with an incomplete holder set", m)
		}
		// The reconciler asked for the environment's first pass, which the scheduler starts within the jitter window.
		sched, err := schedule.ParseSchedule(vulnscan.DefaultSchedule, vulnscan.MinInterval)
		if err != nil {
			t.Fatal(err)
		}
		pclk.Advance(max(schedule.Jitter(l.env.ID, sched, ledgerT0), vulnscan.DefaultPeriodicTick))
		if got := testsupport.Await(t, "the first pass to start", started); got != l.env.ID {
			t.Fatalf("a pass started for %q, want %q", got, l.env.ID)
		}
		testsupport.Await(t, "the first pass to end", ended)

		// The pass's end reached the reconciler, which closes the baseline one coalesce later.
		l.coalesce(t)
		if m := marker(t, l); m.BaselinedAt.IsZero() {
			t.Fatalf("marker = %+v, want the baseline closed by the pass that ended", m)
		}
	})
}

// SC4: the bell's Facts are the reconciler's read-time view: an ignore stored and announced through AlertsChanged leaves
// the bell at the next read, before the coalesce timer fires and with no reconcile. ScanOn follows the policy cache.
func TestVulnScanFindingsBellDeps(t *testing.T) {
	l := newLedgerRig(t)
	l.closeBaseline(t)
	l.hold(t, ledgerKey(1), "nginx:1.27", finding("CVE-2026-0001", 9.8))
	l.runReconciler(t)
	deps := l.vs.findingsBellDeps()

	if !deps.ScanOn(l.env.ID) {
		t.Fatal("ScanOn is false for an environment that scans")
	}
	if nw := l.bell(t).New; len(nw) != 1 {
		t.Fatalf("bell New = %+v, want the one crossing", nw)
	}

	ctx := testsupport.Context(t)
	if _, err := l.vs.ignores.Create(ctx, l.st.Q, vulnscan.IgnoreInput{
		VulnID: "CVE-2026-0001", EnvID: l.env.ID, Category: "accepted_risk", Reason: "not reachable",
	}, "tester", time.Now()); err != nil {
		t.Fatal(err)
	}
	l.vs.alertsChanged(l.env.ID)
	if nw := l.bell(t).New; len(nw) != 0 {
		t.Fatalf("bell New = %+v after the ignore, want it gone at once", nw)
	}
	// The kick is still pending: the coalesce timer has not fired.
	select {
	case r := <-l.reports:
		t.Fatalf("a reconcile of %s ran before the coalesce timer fired", r.env)
	default:
	}

	l.setEnvScan(t, l.env.ID, false)
	if deps.ScanOn(l.env.ID) {
		t.Fatal("ScanOn is true after scanning was turned off")
	}
}

// D-16 ("came back"): an image whose last holder leaves is reconciled by the event of that leave, so its return is raised
// as a new crossing. The container and service leaves drop the image from the holder list with no image row, pinning that
// the event alone reaches a reconcile of the current holder set.
func TestVulnScanHolderLeavesAndReturnsRaisesAgain(t *testing.T) {
	row := func(n int64, typ, action string) dockerx.EventRow {
		return dockerx.EventRow{
			ID: strconv.FormatInt(n, 10), Time: ledgerT0.Add(time.Duration(n) * time.Second), TimeNano: ledgerT0.UnixNano() + n,
			Type: typ, Scope: "local", Action: action, ActorID: "actor-" + strconv.FormatInt(n, 10),
		}
	}
	for _, c := range []struct {
		name, typ, leave, ret string
	}{
		{"image_delete", "image", "delete", "pull"},
		{"container_destroy", "container", "destroy", "create"},
		{"service_update", "service", "update", "update"},
	} {
		t.Run(c.name, func(t *testing.T) {
			l := newLedgerRig(t)
			l.closeBaseline(t)
			k := ledgerKey(1)
			l.hold(t, k, "nginx:1.27", finding("CVE-2026-0001", 9.8))
			l.runReconciler(t)
			// The opening reconcile ran one coalesce after the start.
			t0 := l.clk.Now()
			if nw := l.bell(t).New; len(nw) != 1 || !nw[0].LastCrossedAt.Equal(t0) {
				t.Fatalf("bell New = %+v, want the crossing raised at %v", nw, t0)
			}

			// The watch follows the environment, as monitor.Watch announces it in the server.
			l.vs.holderWatch.Clock = l.clk
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				defer close(done)
				l.vs.holderWatch.Run(ctx)
			}()
			t.Cleanup(func() {
				cancel()
				testsupport.Await(t, "the holder watch to stop", done)
			})
			l.vs.holderWatch.EnvStarted(l.env.ID)
			if got := testsupport.Await(t, "the watch to subscribe", l.feed.subscribed); got != l.env.ID {
				t.Fatalf("the watch subscribed to %q, want %q", got, l.env.ID)
			}

			// The image leaves: nobody holds it, and the event of the leave is all that tells the server.
			l.holders.set(l.env.ID)
			l.feed.send(l.env.ID, row(1, c.typ, c.leave))
			l.coalesce(t)
			if nw := l.bell(t).New; len(nw) != 0 {
				t.Fatalf("bell New = %+v after the image left, want it inactive", nw)
			}
			rows, err := l.vs.alerts.Ledger(testsupport.Context(t), l.env.ID)
			if err != nil || len(rows) != 1 || rows[0].Active {
				t.Fatalf("ledger = %+v, %v; want the one identity inactive", rows, err)
			}

			// Later the image is held again, and its return is a new crossing.
			l.clk.Advance(time.Hour)
			l.holders.add(l.env.ID, scanHolder(l.env.ID, k, "nginx:1.27"))
			l.feed.send(l.env.ID, row(2, c.typ, c.ret))
			l.coalesce(t)
			nw := l.bell(t).New
			if len(nw) != 1 || nw[0].Repository != "docker.io/library/nginx" || !nw[0].LastCrossedAt.After(t0) {
				t.Fatalf("bell New = %+v, want nginx raised again after %v", nw, t0)
			}
		})
	}
}

// IN-05, D-15: after a TierPlan restart the reconciler's opening pass runs before the agents reconnect and sees nothing
// held, and the holder watch is only told of an environment's first agent. An agent session start (a second agent, a
// reconnect) kicks the reconciler through the envs service's session watcher, so the bell catches up within one coalesce
// with no new stored result. The control run holds the same and advances the same clock with no kick.
func TestVulnScanAgentSessionStartCatchesBellUp(t *testing.T) {
	// start is the rig after the opening reconcile, which found nothing held, with the image now held and its result
	// already stored, as when the agents reconnect after the pass.
	start := func(t *testing.T) *ledgerRig {
		l := newLedgerRig(t)
		l.closeBaseline(t)
		l.runReconciler(t)
		if nw := l.bell(t).New; len(nw) != 0 {
			t.Fatalf("bell New = %+v after the opening reconcile of an environment that holds nothing, want none", nw)
		}
		k := ledgerKey(1)
		l.holders.add(l.env.ID, scanHolder(l.env.ID, k, "nginx:1.27"))
		l.store(t, k, vulnscan.ScopeShared, finding("CVE-2026-0001", 9.8))
		return l
	}

	t.Run("a session start", func(t *testing.T) {
		l := start(t)
		l.vs.agentSessionStarted(l.env.ID)
		l.coalesce(t)
		nw := l.bell(t).New
		if len(nw) != 1 || nw[0].Repository != "docker.io/library/nginx" {
			t.Fatalf("bell New = %+v one coalesce after the session start, want nginx raised", nw)
		}
	})

	t.Run("control with no kick", func(t *testing.T) {
		l := start(t)
		l.clk.Advance(vulnscan.DefaultAlertCoalesce)
		select {
		case r := <-l.reports:
			t.Fatalf("a reconcile of %s ran with no kick", r.env)
		default:
		}
		if nw := l.bell(t).New; len(nw) != 0 {
			t.Fatalf("bell New = %+v with no kick, want none: the catch-up must come from the session start", nw)
		}
	})
}

// IN-05, D-16: a swarm node that comes back reaches the server only as a node update event (the feed drops its old and
// new state), and the image its containers hold is held again once it is. The update kicks the reconciler, so the bell
// catches up within one coalesce with no new stored result.
func TestVulnScanNodeBackCatchesBellUp(t *testing.T) {
	l := newLedgerRig(t)
	l.closeBaseline(t)
	l.runReconciler(t)
	if nw := l.bell(t).New; len(nw) != 0 {
		t.Fatalf("bell New = %+v after the opening reconcile of an environment that holds nothing, want none", nw)
	}

	// The watch follows the environment, as monitor.Watch announces it in the server.
	l.vs.holderWatch.Clock = l.clk
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.vs.holderWatch.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		testsupport.Await(t, "the holder watch to stop", done)
	})
	l.vs.holderWatch.EnvStarted(l.env.ID)
	if got := testsupport.Await(t, "the watch to subscribe", l.feed.subscribed); got != l.env.ID {
		t.Fatalf("the watch subscribed to %q, want %q", got, l.env.ID)
	}

	// The node returns: its image is held and its result is stored already, and the event is all that tells the server.
	k := ledgerKey(1)
	l.holders.add(l.env.ID, scanHolder(l.env.ID, k, "nginx:1.27"))
	l.store(t, k, vulnscan.ScopeShared, finding("CVE-2026-0001", 9.8))
	l.feed.send(l.env.ID, dockerx.EventRow{
		ID: "1", Time: ledgerT0.Add(time.Second), TimeNano: ledgerT0.UnixNano() + 1,
		Type: "node", Scope: "swarm", Action: "update", ActorID: "node-1",
	})
	l.coalesce(t)
	nw := l.bell(t).New
	if len(nw) != 1 || nw[0].Repository != "docker.io/library/nginx" {
		t.Fatalf("bell New = %+v one coalesce after the node update, want nginx raised", nw)
	}
}

// noNodes is the gate's node reader for a test that only looks at what the wiring builds.
type noNodes struct{}

func (noNodes) SwarmNodeTargets(context.Context, string) (map[string]envs.NodeRef, error) {
	return nil, nil
}

func (noNodes) NodeNames(context.Context, string) (map[string]string, error) { return nil, nil }

func (noNodes) ManagerNodeID(context.Context, string) (string, error) { return "", nil }

// Phase 35, D-22: the gate wire builds is the one the stack operations and the image updates are given, and the absence
// of one reaches them as a nil interface, never a typed nil that their nil checks would read as a gate.
func TestVulnScanGateWired(t *testing.T) {
	t.Parallel()
	vs := buildVulnScan(vulnScanInputs{Store: storetest.New(t), Log: slog.New(slog.DiscardHandler)})
	if got := scanGateOf(vs); got != nil {
		t.Fatalf("scanGateOf before wire = %#v, want a nil interface", got)
	}
	vs.wire(vulnScanWiring{})
	if got := scanGateOf(vs); got != nil {
		t.Fatalf("scanGateOf of a wire with no nodes = %#v, want a nil interface", got)
	}
	vs.wire(vulnScanWiring{Nodes: noNodes{}})
	got := scanGateOf(vs)
	if got == nil {
		t.Fatal("scanGateOf after wire with nodes = nil, want the gate")
	}
	if g, ok := got.(*vulnscan.Gate); !ok || g != vs.gate || g.Service == nil || g.Viewer == nil || g.Store == nil {
		t.Fatalf("scanGateOf = %#v, want the vulnScan's own gate built from its service, store and viewer", got)
	}
	if scanGateOf(nil) != nil {
		t.Fatal("scanGateOf(nil) is not a nil interface")
	}
}
