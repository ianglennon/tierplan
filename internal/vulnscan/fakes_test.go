// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
)

// hubCall is one request the fake hub received.
type hubCall struct {
	Agent string
	Call  tunnel.ScanCall
}

// hubStep is one scripted answer of the fake hub.
type hubStep func(ctx context.Context, call tunnel.ScanCall) (tunnel.ScanOutcome, error)

// fakeHub is a ScanHub whose agents answer from a script. An agent with no script left answers with the report
// of the key its image is registered for (images), or with image_gone when it has none. A channel in holds is
// waited on inside RunScan, with started told first, so a test can keep an agent's scan open.
type fakeHub struct {
	mu      sync.Mutex
	views   map[string]tunnel.ScanView
	images  map[string]Key
	scripts map[string][]hubStep
	calls   []hubCall
	offers  []string
	started chan hubCall
	holds   map[string]chan struct{}
	offerCh chan string
	active  int
	peak    int
	// onCall, when set, runs inside RunScan after the call is logged.
	onCall func(hubCall)
}

func newFakeHub() *fakeHub {
	return &fakeHub{
		views: map[string]tunnel.ScanView{}, images: map[string]Key{}, scripts: map[string][]hubStep{},
		started: make(chan hubCall, 64), holds: map[string]chan struct{}{}, offerCh: make(chan string, 64),
	}
}

func (h *fakeHub) ScanView(agentID string) (tunnel.ScanView, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	v, ok := h.views[agentID]
	return v, ok
}

func (h *fakeHub) OfferDB(agentID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.offers = append(h.offers, agentID)
	h.offerCh <- agentID
	_, ok := h.views[agentID]
	return ok
}

func (h *fakeHub) RunScan(ctx context.Context, agentID string, call tunnel.ScanCall) (tunnel.ScanOutcome, error) {
	h.mu.Lock()
	c := hubCall{Agent: agentID, Call: call}
	h.calls = append(h.calls, c)
	var step hubStep
	if q := h.scripts[agentID]; len(q) > 0 {
		step, h.scripts[agentID] = q[0], q[1:]
	}
	hold, onCall := h.holds[agentID], h.onCall
	h.active++
	h.peak = max(h.peak, h.active)
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		h.active--
		h.mu.Unlock()
	}()

	h.started <- c
	if onCall != nil {
		onCall(c)
	}
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return tunnel.ScanOutcome{}, ctx.Err()
		}
	}
	if step != nil {
		return step(ctx, call)
	}
	return h.defaultOutcome(call), nil
}

// defaultOutcome is the honest answer: the report of the key the image is registered for.
func (h *fakeHub) defaultOutcome(call tunnel.ScanCall) tunnel.ScanOutcome {
	req := call.Request
	if req.Mode == scanwire.ModeRematch {
		k := Key{Digest: req.ConfigDigest, Platform: req.Platform}
		return okOutcome(k)
	}
	h.mu.Lock()
	k, ok := h.images[req.Image]
	h.mu.Unlock()
	if !ok {
		return errOutcome(scanwire.ErrImageGone)
	}
	return okOutcome(k)
}

func (h *fakeHub) requests() []hubCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.calls)
}

func (h *fakeHub) offered() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.offers)
}

// holdAgent makes every scan on the agent wait until the returned channel is closed.
func (h *fakeHub) holdAgent(agent string) chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	ch := make(chan struct{})
	h.holds[agent] = ch
	return ch
}

func (h *fakeHub) peakActive() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.peak
}

// script queues answers for an agent, used one per request.
func (h *fakeHub) script(agent string, steps ...hubStep) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.scripts[agent] = append(h.scripts[agent], steps...)
}

// okOutcome is a scan that found the key's content and carries a report with one finding.
func okOutcome(k Key) tunnel.ScanOutcome {
	return ingestOutcome(ingestReport(k, testFinding("CVE-2024-0001")), nil)
}

func errOutcome(code string) tunnel.ScanOutcome {
	return tunnel.ScanOutcome{Result: scanwire.ScanResult{T: scanwire.TypeScanResult, JobID: "job-1", Error: code}}
}

func answer(o tunnel.ScanOutcome, err error) hubStep {
	return func(context.Context, tunnel.ScanCall) (tunnel.ScanOutcome, error) { return o, err }
}

// gone is the answer of an agent whose session ended.
func gone() hubStep { return answer(tunnel.ScanOutcome{}, tunnel.ErrAgentGone) }

// fakeHolders is a HolderLister over a fixed list per environment.
type fakeHolders struct {
	mu    sync.Mutex
	byEnv map[string][]Holder
	errs  map[string]error
	reads map[string]int
	// incomplete names the environments whose HoldersComplete says the set is not complete.
	incomplete map[string]bool
	// readCh is told the environment of every read, so a test can wait for a dispatch pass to have planned.
	readCh chan string
}

func newFakeHolders() *fakeHolders {
	return &fakeHolders{byEnv: map[string][]Holder{}, errs: map[string]error{}, reads: map[string]int{}, incomplete: map[string]bool{}, readCh: make(chan string, 256)}
}

func (f *fakeHolders) Holders(_ context.Context, envID string) ([]Holder, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads[envID]++
	select {
	case f.readCh <- envID:
	default:
	}
	if err := f.errs[envID]; err != nil {
		return nil, err
	}
	return slices.Clone(f.byEnv[envID]), nil
}

// HoldersComplete answers like Holders and says the set is complete unless markIncomplete said otherwise.
func (f *fakeHolders) HoldersComplete(ctx context.Context, envID string) ([]Holder, bool, error) {
	hs, err := f.Holders(ctx, envID)
	if err != nil {
		return nil, false, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return hs, !f.incomplete[envID], nil
}

func (f *fakeHolders) markIncomplete(envID string, v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.incomplete[envID] = v
}

func (f *fakeHolders) set(envID string, hs ...Holder) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.byEnv[envID] = hs
}

// classicHolder is a connected holder on a classic store, whose inspect ID is the key's digest.
func classicHolder(env, agent string, k Key) Holder {
	return Holder{
		EnvID: env, AgentID: agent, NodeID: agent, Role: "worker", Connected: true, StoreKind: dockerx.StoreKindClassic,
		InspectID: k.Digest, Platform: k.Platform, Hint: HintOf(k.Platform, []string{"layer-" + k.Digest}),
	}
}

// hintHolder is a connected holder whose key is not known: a containerd store, an inspect ID of its own, and the
// layers named by layer, which two holders share when they hold the same content up to the config.
func hintHolder(env, agent, inspectID, layer string) Holder {
	return Holder{
		EnvID: env, AgentID: agent, NodeID: agent, Role: "worker", Connected: true, StoreKind: dockerx.StoreKindContainerd,
		InspectID: inspectID, Platform: "linux/amd64", Hint: HintOf("linux/amd64", []string{layer}),
	}
}

// idleView is the scan view of an agent that can take work, with its DB at the mirror's build.
func idleView(concurrency int) tunnel.ScanView {
	return tunnel.ScanView{
		Facts: wire.ScanFacts{
			V: wire.ScanProtoVersion, Scanner: "trivy", ScannerVersion: "0.77.0", ScannerDigest: ingestScanner,
			State: wire.ScanStateIdle, DB: wire.ScanDBPresent, DBSchema: 2,
			Limits: wire.ScanLimits{Concurrency: concurrency},
		},
		DB: tunnel.AgentDB{DB: wire.ScanDBPresent, Schema: 2, BuiltAt: ingestDBBuilt},
	}
}

// rig is a Service over a migrated database, a fake hub, fake holders and a fake clock.
type rig struct {
	t       *testing.T
	store   *Store
	clk     *testClock
	hub     *fakeHub
	holders *fakeHolders
	svc     *Service
	cache   *PolicyCache
	ps      *PolicyStore
	cancel  context.CancelFunc
	done    chan struct{}
}

// newRig builds a rig with the named environments present. The service is not running: call start.
func newRig(t *testing.T, envs ...string) *rig {
	t.Helper()
	st := storetest.New(t)
	for _, id := range envs {
		if _, err := st.Write.Exec(`INSERT INTO environments (id, kind, name, socket_path, enabled, created_at, updated_at)
			VALUES (?, 'agent', ?, '', 1, 1, 1)`, id, id); err != nil {
			t.Fatal(err)
		}
	}
	clk := newTestClock(storeT0)
	r := &rig{t: t, clk: clk, hub: newFakeHub(), holders: newFakeHolders(), ps: &PolicyStore{Q: st.Q, W: st.Write}}
	r.store = NewStore(st, clk.Now)
	r.cache = &PolicyCache{Store: r.ps, Envs: func(context.Context) ([]string, error) { return slices.Clone(envs), nil }}
	if err := r.cache.Load(testsupport.Context(t)); err != nil {
		t.Fatal(err)
	}
	ing := &Ingester{Store: r.store, Now: clk.Now}
	r.svc = NewService(ServiceConfig{
		Store: r.store, Policy: r.cache, Holders: r.holders, Hub: r.hub, Ingest: ing, Clock: clk, Tick: DefaultTick,
		Mirror: func(int) (time.Time, bool) { return ingestDBBuilt, true },
	})
	return r
}

// start runs the service until the test ends.
func (r *rig) start() {
	r.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	r.done = make(chan struct{})
	go func() {
		defer close(r.done)
		r.svc.Run(ctx)
	}()
	r.t.Cleanup(r.stop)
}

// stop ends the service and waits for it.
func (r *rig) stop() {
	if r.cancel == nil {
		return
	}
	r.cancel()
	testsupport.Await(r.t, "the service to stop", r.done)
	r.cancel = nil
}

// setPolicy saves an environment's overrides and reloads the cache.
func (r *rig) setPolicy(env string, o Overrides) {
	r.t.Helper()
	ctx := testsupport.Context(r.t)
	_, v, err := r.ps.Env(ctx, env)
	if err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.ps.SetEnv(ctx, r.ps.Q, env, o, v, "test", storeT0); err != nil {
		r.t.Fatal(err)
	}
	if err := r.cache.Load(ctx); err != nil {
		r.t.Fatal(err)
	}
}

// addAgent registers an agent that can take work, with the given concurrency.
func (r *rig) addAgent(agent string, concurrency int) {
	r.hub.mu.Lock()
	defer r.hub.mu.Unlock()
	r.hub.views[agent] = idleView(concurrency)
}

// holdersOf returns the holders now listed for env.
func (r *rig) holdersOf(env string) []Holder {
	hs, _ := r.holders.Holders(context.Background(), env)
	return hs
}

// setDB sets the build of the DB an agent holds.
func (r *rig) setDB(agent string, built time.Time) {
	r.hub.mu.Lock()
	defer r.hub.mu.Unlock()
	v := r.hub.views[agent]
	v.DB.BuiltAt = built
	r.hub.views[agent] = v
}

// addClassic puts a classic holder of k on an agent in env, adds the agent and teaches the hub the image.
func (r *rig) addClassic(env, agent string, k Key) Holder {
	r.t.Helper()
	h := classicHolder(env, agent, k)
	cur, _ := r.holders.Holders(context.Background(), env)
	r.holders.set(env, append(cur, h)...)
	r.addAgent(agent, 1)
	r.hub.mu.Lock()
	r.hub.images[h.InspectID] = k
	r.hub.mu.Unlock()
	return h
}

// addHint puts a holder with an unknown key on an agent in env; the hub answers its image with the report of k.
func (r *rig) addHint(env, agent, inspectID, layer string, k Key) Holder {
	r.t.Helper()
	h := hintHolder(env, agent, inspectID, layer)
	cur, _ := r.holders.Holders(context.Background(), env)
	r.holders.set(env, append(cur, h)...)
	r.addAgent(agent, 1)
	r.hub.mu.Lock()
	r.hub.images[inspectID] = k
	r.hub.mu.Unlock()
	return h
}

// newWaiter returns a waiter for env and the channel its events arrive on.
func newWaiter(env string) (Waiter, <-chan Event) {
	ch := make(chan Event, 256)
	return Waiter{EnvID: env, Notify: func(e Event) { ch <- e }}, ch
}

// awaitOutcome waits for the waiter's final event and returns its outcome, together with the progress states before it.
func awaitOutcome(t *testing.T, ch <-chan Event) (Outcome, []string) {
	t.Helper()
	var states []string
	for {
		e := testsupport.Await(t, "the item's outcome", ch)
		switch e.Kind {
		case EventProgress:
			states = append(states, e.Progress.State)
		case EventOutcome:
			return e.Outcome, states
		}
	}
}

// awaitProgress waits for the waiter to be told the state, and fails if its outcome comes first.
func awaitProgress(t *testing.T, ch <-chan Event, state string) {
	t.Helper()
	for {
		e := testsupport.Await(t, "the progress state "+state, ch)
		if e.Kind == EventOutcome {
			t.Fatalf("the item ended (%+v) before it reported %q", e.Outcome, state)
		}
		if e.Progress.State == state {
			return
		}
	}
}

// keyReq is a request for a known key.
func keyReq(k Key, env string, prio Priority, w Waiter) Request {
	return Request{Target: Target{Key: &k}, Scope: ScopeShared, EnvID: env, Priority: prio, Mode: ModeScan, Waiter: w}
}

// hintReq is a request for content whose key is not known.
func hintReq(h Holder, env string, prio Priority, w Waiter) Request {
	return Request{Target: Target{Hint: h.Hint}, Scope: ScopeShared, EnvID: env, Priority: prio, Mode: ModeScan, Waiter: w}
}

var errBoom = errors.New("boom")
