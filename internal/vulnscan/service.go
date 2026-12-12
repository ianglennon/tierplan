// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/proto/scanwire"
)

// ScanHub is what the service needs of the tunnel hub; *tunnel.Hub is one.
type ScanHub interface {
	// RunScan runs one scan or rematch on the live session of an agent.
	RunScan(ctx context.Context, agentID string, call tunnel.ScanCall) (tunnel.ScanOutcome, error)
	// ScanView is the scan facts and the DB view of a live agent; false when it has none.
	ScanView(agentID string) (tunnel.ScanView, bool)
	// OfferDB offers a live agent the mirror's DB; false when the agent has no live session.
	OfferDB(agentID string) bool
}

// HolderLister lists the holders of an environment's images; *HolderSource is one.
type HolderLister interface {
	Holders(ctx context.Context, envID string) ([]Holder, error)
}

// FreshHolderLister is a HolderLister that can also list the holders after asking the nodes again now; *HolderSource is
// one. The gate reads through it once the deploy or the update has put its image on the nodes.
type FreshHolderLister interface {
	HolderLister
	HoldersFresh(ctx context.Context, envID string) ([]Holder, error)
}

var (
	_ ScanHub              = (*tunnel.Hub)(nil)
	_ HolderLister         = (*HolderSource)(nil)
	_ FreshHolderLister    = (*HolderSource)(nil)
	_ CompleteHolderLister = (*HolderSource)(nil)
)

// The service's timings and bounds (D-13, D-14).
const (
	// DefaultTick is how often the dispatcher plans the waiting items again when nothing kicked it.
	DefaultTick = 5 * time.Second
	// MaxAttempts is how many tries an item gets when the agent goes away under it (D-14).
	MaxAttempts = 2
	// deadlineSlack is added to a scan's time budget to give the hard deadline (D-14).
	deadlineSlack = 2 * time.Minute
)

// The states of an Outcome the service gives.
const (
	StateScanned     = "scanned"
	StateFailed      = "failed"
	StateSkipped     = "skipped"
	StateUnscannable = "unscannable"
	StateCancelled   = "cancelled"
)

// ProgressAssigned is the Progress state a waiter is sent when its item starts on an agent. The agent's own
// states (queued, exporting, scanning) follow it.
const ProgressAssigned = "assigned"

// The item codes the service gives besides the planner's reasons and the wire's codes.
const (
	// CodeInvalidRequest: the request that was submitted names no content, no scope or a priority that is not one.
	CodeInvalidRequest = "invalid_request"
	// CodeStoreError: the result could not be stored.
	CodeStoreError = "store_error"
	// ReasonResolved ends an item of content with no known key whose holders have all been resolved by an alias
	// since it was queued, or exported by the item itself: there is nothing left for it to scan and nothing failed.
	ReasonResolved = "resolved"
)

// ServiceConfig is what a Service is built from.
type ServiceConfig struct {
	Store   *Store
	Policy  *PolicyCache
	Holders HolderLister
	Hub     ScanHub
	Ingest  *Ingester
	// Mirror returns the build time of the DB of a schema that the server's mirror holds.
	Mirror func(schema int) (time.Time, bool)
	// MirrorPending reports whether the mirror's first DB of a schema is on its way. Nil means never.
	MirrorPending func(schema int) bool
	// Clock is the clock of the tick and of the hard deadline; nil means the wall clock.
	Clock stackops.Clock
	// Tick is how often the waiting items are planned again; zero means DefaultTick.
	Tick time.Duration
	Log  *slog.Logger
	// NewJobID makes the job ID of a request; nil means a UUIDv7.
	NewJobID func() string
	// OnStored, when set, is told after each result the ingester stored (a scan or a re-match), with its key and scope,
	// outside every service lock (D-16). A refused report and a re-match that was not saved never call it. It must only
	// record work for the ledger reconciler and never block: it runs on the scan worker.
	OnStored func(k Key, scope Scope)
}

// Service is the scan service's engine (D-12, D-13): a dispatcher that plans each queued item late, onto a live
// holder, runs it through the hub, ingests the outcome and tells the item's waiters. It keeps nothing in the
// database about what is queued or scanning (D-14), and a scan never takes the environment operation lock.
type Service struct {
	ServiceConfig

	queue    *Queue
	inflight *InFlight
	kick     chan struct{}
	wid      atomic.Uint64
	wg       sync.WaitGroup

	// mu guards what the dispatcher and the workers share about the items in flight. None of it is persisted
	// (D-14): it is dropped when its item ends, and pruned when the queue no longer holds the item.
	mu sync.Mutex
	// busy holds, for each item, the agents that answered busy since the last tick (D-13).
	busy map[ItemID]map[string]bool
	// offers holds, for each item waiting for a DB, when each agent was offered one (D-10a).
	offers map[ItemID]map[string]time.Time
	// fetching holds, for each item waiting for the mirror's first DB (Decision.AwaitMirror), when it began to wait.
	fetching map[ItemID]time.Time
	// groups holds, for each running hint item, the inspect IDs it has exported and the keys it stored (D-04).
	groups map[ItemID]*hintGroup
	// revoked holds the agents revoked since the server started (NoteRevoked): a scan that was on one of them when
	// it was revoked must not be stored unmarked (D-03).
	revoked map[string]bool
}

// hintGroup is what one item of content with no known key has done so far. The item exports each distinct
// inspect ID among its holders at most once and one at a time; after each accepted export the aliases decide
// whether another is needed, so a hint never yields a key and holders that share an inspect ID share one export.
type hintGroup struct {
	exported map[string]bool
	keys     []Key
}

// NewService returns a Service over cfg. Its queue starts with the caps the policy's defaults give.
func NewService(cfg ServiceConfig) *Service {
	if cfg.Clock == nil {
		cfg.Clock = stackops.RealClock()
	}
	if cfg.Tick <= 0 {
		cfg.Tick = DefaultTick
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.NewJobID == nil {
		cfg.NewJobID = func() string { return uuid.Must(uuid.NewV7()).String() }
	}
	caps := DefaultCaps()
	if cfg.Policy != nil {
		d := cfg.Policy.Defaults()
		caps = Caps{Env: d.EnvCap, Global: d.GlobalCap, RematchGlobal: d.RematchConcurrency}
	}
	return &Service{
		ServiceConfig: cfg, queue: NewQueue(caps), inflight: NewInFlight(), kick: make(chan struct{}, 1),
		busy: map[ItemID]map[string]bool{}, offers: map[ItemID]map[string]time.Time{}, fetching: map[ItemID]time.Time{}, groups: map[ItemID]*hintGroup{},
		revoked: map[string]bool{},
	}
}

// waiterIDBase keeps the IDs the service gives apart from the small ones a caller picks for itself.
const waiterIDBase = 1 << 40

func (s *Service) policy(envID string) Policy {
	if s.Policy == nil {
		return Effective(DefaultPolicy(), Overrides{})
	}
	return s.Policy.Effective(envID)
}

func (s *Service) kickNow() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// notify sends e to every waiter that has a Notify.
func notify(ws []Waiter, e Event) {
	for _, w := range ws {
		if w.Notify != nil {
			w.Notify(e)
		}
	}
}

// Submit queues a request, or attaches its waiter to the item already queued for the same content and scope,
// and wakes the dispatcher. It returns the waiter's ID, which the service gives when the request's waiter has
// none; Cancel takes it with the item's ID. A request the queue refuses is not queued: the waiter is told it
// failed with CodeInvalidRequest and the result is 0.
func (s *Service) Submit(req Request) uint64 {
	if req.Waiter.ID == 0 {
		req.Waiter.ID = waiterIDBase + s.wid.Add(1)
	}
	if _, err := s.queue.Add(req); err != nil {
		s.Log.Warn("a scan request was refused", "err", err)
		notify([]Waiter{req.Waiter}, Event{Kind: EventOutcome, Outcome: Outcome{State: StateFailed, Code: CodeInvalidRequest, Detail: err.Error()}})
		return 0
	}
	s.kickNow()
	return req.Waiter.ID
}

// NoteRevoked tells the service that agents were revoked. A scan that is running on one of them is not stored as
// the work of a trusted agent: one that returns after this is retried on another holder, and one that was stored
// in the meantime is marked source_revoked and queued again (D-03).
func (s *Service) NoteRevoked(agentIDs ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range agentIDs {
		s.revoked[id] = true
	}
}

func (s *Service) agentRevoked(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.revoked[id]
}

// storedFromRevoked handles a result that was stored by an agent revoked while the scan ran: every result the agent
// produced is marked, and the key is asked for again as a forced scan on another holder. The request is returned for
// the caller to submit once the item has ended, since it names the item that is still running (D-03).
func (s *Service) storedFromRevoked(ctx context.Context, it *Item, a Assignment, k Key) []Request {
	if _, err := s.Store.MarkSourceRevokedByAgent(ctx, []string{a.AgentID}); err != nil {
		if ctx.Err() == nil {
			s.Log.Error("a result stored from an agent revoked mid-scan could not be marked; the next reconcile will", "agent", a.AgentID, "err", err)
		}
		return nil
	}
	return []Request{{
		Target: Target{Key: &k}, Scope: it.Scope, EnvID: a.EnvID, Priority: PriorityOnDemand, Mode: ModeScan, Force: true,
		Waiter: Waiter{EnvID: a.EnvID},
	}}
}

// ItemIDOf is the ID of the item a request is queued under.
func ItemIDOf(req Request) ItemID {
	return ItemID{Content: req.Target.Content(), Scope: req.Scope}
}

// Cancel takes one waiter off an item. It returns true when that dropped a waiting item nobody else wanted.
// A running item finishes and its result is stored whatever happens to its waiters (D-20). The waiter is not
// told: the caller that cancelled knows.
func (s *Service) Cancel(id ItemID, waiterID uint64) bool {
	return s.queue.Remove(id, waiterID)
}

// CancelWaiting takes one waiter off an item only while the item is waiting in the queue, and reports whether it
// did. When it is false the item is running or has ended, and the waiter is told its outcome: the scan of a running
// item finishes and its result is stored whatever happens to its waiters (D-20). The check and the removal are one
// step, which is what a caller that then reports the waiter's item as cancelled needs.
func (s *Service) CancelWaiting(id ItemID, waiterID uint64) bool {
	return s.queue.RemoveWaiting(id, waiterID)
}

// CancelEnv takes every waiter of the environment off the items, ends them cancelled and returns how many
// there were. A scan that is running finishes and is stored (D-20, D-24).
func (s *Service) CancelEnv(envID string) int {
	removed := s.queue.CancelEnv(envID)
	notify(removed, Event{Kind: EventOutcome, Outcome: Outcome{State: StateCancelled}})
	return len(removed)
}

// InFlight is the set of images under export, for the janitor (D-21).
func (s *Service) InFlight() *InFlight { return s.inflight }

// Live lists the items queued or scanning that concern an environment, from memory (D-14).
func (s *Service) Live(envID string) []ItemView { return s.queue.Snapshot(envID) }

// SetCaps replaces the queue's caps (D-13) and wakes the dispatcher.
func (s *Service) SetCaps(c Caps) {
	s.queue.SetCaps(c)
	s.kickNow()
}

// Caps are the caps the queue runs under now, as SetCaps last set them. The wiring's tests read them.
func (s *Service) Caps() Caps { return s.queue.Caps() }

// Run dispatches until ctx ends: on a kick, and at every tick of the clock, it plans the waiting items. It
// waits for the scans it started before it returns; they end with ctx.
func (s *Service) Run(ctx context.Context) {
	defer s.wg.Wait()
	tick := s.Clock.After(s.Tick)
	s.dispatch(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.kick:
			s.dispatch(ctx)
		case <-tick:
			s.clearBusy()
			s.dispatch(ctx)
			tick = s.Clock.After(s.Tick)
		}
	}
}

// pass is what one run of the dispatcher memoises: the holders of each environment, which it reads once.
type pass struct {
	holders map[string][]Holder
	failed  map[string]bool
	// dropped holds the holders an item was planned from when the planner dropped it, for the failure rows.
	dropped map[ItemID][]Holder
}

func (s *Service) holdersOf(ctx context.Context, p *pass, envID string) []Holder {
	if hs, ok := p.holders[envID]; ok {
		return hs
	}
	hs, err := s.Holders.Holders(ctx, envID)
	if err != nil {
		if ctx.Err() == nil {
			s.Log.Warn("could not list the holders of an environment for a scan", "environment_id", envID, "err", err)
		}
		p.failed[envID] = true
		hs = nil
	}
	p.holders[envID] = hs
	return hs
}

// dispatch places every waiting item that can be placed now, and ends the ones the planner drops.
func (s *Service) dispatch(ctx context.Context) {
	s.prune()
	p := &pass{holders: map[string][]Holder{}, failed: map[string]bool{}, dropped: map[ItemID][]Holder{}}
	for ctx.Err() == nil {
		step, ok := s.queue.Next(s.planner(ctx, p))
		if !ok {
			return
		}
		if step.Dropped != "" {
			s.drop(ctx, p, step)
			continue
		}
		h := s.holderOf(p, step.Assignment)
		s.wg.Add(1)
		go s.work(ctx, step, h)
	}
}

// holderOf finds the holder an assignment names in the pass's holders.
func (s *Service) holderOf(p *pass, a Assignment) Holder {
	for _, h := range p.holders[a.EnvID] {
		if h.AgentID == a.AgentID && h.NodeID == a.NodeID && h.InspectID == a.Image {
			return h
		}
	}
	return Holder{EnvID: a.EnvID, AgentID: a.AgentID, NodeID: a.NodeID, InspectID: a.Image, Platform: a.Platform}
}

// ResolveHolder gives the content key of a holder's image as readerEnv may know it (D-04, D-04a): from an alias
// for its own inspect ID (the reader's own scope, then shared); else, when the holder's store is exactly the
// classic one, from the inspect ID, which is then the config digest; else it reports the key unknown. An
// unknown store kind is never read as classic, so such a holder is planned under its hint until an alias for
// its own inspect ID exists.
func (s *Service) ResolveHolder(ctx context.Context, readerEnv string, h Holder) (Key, bool, error) {
	if h.InspectID == "" || h.Platform == "" {
		return Key{}, false, nil
	}
	k, ok, err := s.Store.ResolveAlias(ctx, readerEnv, h.InspectID, h.Platform)
	if err != nil || ok {
		return k, ok, err
	}
	if h.StoreKind == dockerx.StoreKindClassic {
		if k, err := NewKey(h.InspectID, h.Platform); err == nil {
			return k, true, nil
		}
	}
	return Key{}, false, nil
}

// candidateEnvs are the environments whose holders may produce the item's scope (D-03): for a shared item the
// waiters' environments that share their results, for an item scoped to an environment that environment.
func (s *Service) candidateEnvs(it *Item) []string {
	var out []string
	for _, env := range it.Envs() {
		if it.Scope == ScopeShared && !s.policy(env).ShareResults || it.Scope != ScopeShared && Scope(env) != it.Scope {
			continue
		}
		out = append(out, env)
	}
	return out
}

// matching returns the holders in the candidate environments that hold the item's content: for a keyed item
// those whose key resolves to it, for a hint item those with the hint whose key is still unknown and whose
// inspect ID the item has not exported yet. failed is true when an environment's holders could not be read.
// settled is true for a hint item that has holders with its hint, none of which is left to export: each one
// resolves through an alias now, or was exported by this item.
func (s *Service) matching(ctx context.Context, p *pass, it *Item) (match []Holder, failed, settled bool) {
	var exported map[string]bool
	if it.Target.Key == nil {
		exported = s.exportedBy(it.ID)
	}
	for _, env := range s.candidateEnvs(it) {
		hs := s.holdersOf(ctx, p, env)
		failed = failed || p.failed[env]
		for _, h := range hs {
			k, known, err := s.ResolveHolder(ctx, env, h)
			if err != nil {
				if ctx.Err() == nil {
					s.Log.Warn("could not resolve the key of a holder", "environment_id", env, "err", err)
				}
				failed = true
				continue
			}
			switch {
			case it.Target.Key != nil:
				if known && k == *it.Target.Key {
					match = append(match, h)
				}
			case h.Hint != "" && h.Hint == it.Target.Hint:
				if known || exported[h.InspectID] {
					settled = true
				} else {
					match = append(match, h)
				}
			}
		}
	}
	return match, failed, settled && len(match) == 0
}

// exportedBy returns the inspect IDs a hint item has exported so far.
func (s *Service) exportedBy(id ItemID) map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if g := s.groups[id]; g != nil {
		return maps.Clone(g.exported)
	}
	return nil
}

// noteExport records an accepted export of a hint item and returns the keys the item has stored so far.
func (s *Service) noteExport(id ItemID, inspectID string, k Key) []Key {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.groups[id]
	if g == nil {
		g = &hintGroup{exported: map[string]bool{}}
		s.groups[id] = g
	}
	g.exported[inspectID] = true
	if !slices.Contains(g.keys, k) {
		g.keys = append(g.keys, k)
	}
	return slices.Clone(g.keys)
}

// storedKeys returns the keys a hint item has stored so far.
func (s *Service) storedKeys(id ItemID) []Key {
	s.mu.Lock()
	defer s.mu.Unlock()
	if g := s.groups[id]; g != nil {
		return slices.Clone(g.keys)
	}
	return nil
}

// withKeys adds the keys a hint item stored to the outcome it ends with: an item whose second export failed
// still stored the first.
func withKeys(o Outcome, keys []Key) Outcome {
	if len(keys) == 0 || len(o.Keys) > 0 {
		return o
	}
	o.Keys, o.Stored = keys, true
	last := keys[len(keys)-1]
	o.Key = &last
	return o
}

// factsOf is the planner's view of an agent: the facts it reported and the DB it holds now.
func (s *Service) factsOf(agentID string) (AgentFacts, bool) {
	if s.Hub == nil {
		return AgentFacts{}, false
	}
	v, ok := s.Hub.ScanView(agentID)
	if !ok {
		return AgentFacts{}, false
	}
	f := v.Facts
	return AgentFacts{Facts: &f, DBBuiltAt: BuildTime(v.DB.BuiltAt), DBSchema: v.DB.Schema}, true
}

// planner is the function Queue.Next calls for each waiting item: it computes the item's candidate holders
// live and asks Plan (D-12, late binding).
func (s *Service) planner(ctx context.Context, p *pass) func(*Item, Load) Decision {
	return func(it *Item, load Load) Decision {
		holders, failed, settled := s.matching(ctx, p, it)
		if len(holders) == 0 && failed {
			// An environment could not be read: that says nothing about the content.
			return Decision{Wait: true}
		}
		if settled {
			return Decision{Drop: ReasonResolved}
		}
		usable := holders
		if skip := s.busyAgents(it.ID); len(skip) > 0 {
			usable = slices.DeleteFunc(slices.Clone(holders), func(h Holder) bool { return skip[h.AgentID] })
			if len(usable) == 0 {
				// Every holder answered busy since the last tick: wait for it, it is not unscannable.
				return Decision{Wait: true}
			}
		}
		in := PlanInput{
			Item: it, Holders: usable, Facts: s.factsOf, Load: load, Caps: s.queue.Caps(), Mirror: secondsMirror(s.Mirror),
			MirrorPending: s.MirrorPending, ScanOn: func(envID string) bool { return s.policy(envID).Enabled },
		}
		d := Plan(in)
		if d.AwaitMirror && s.fetchWaited(it.ID) {
			// The mirror's first DB has not landed in FirstFetchWait: place the scan as before, where it fails
			// db_missing, rather than keep it queued behind a fetch that may never succeed.
			in.NoDBWait = true
			d = Plan(in)
		}
		if d.Wait && len(d.OfferDB) > 0 {
			d = s.offerDB(it, d)
			if d.Drop != "" && it.Mode == ModeScan {
				// The DB did not arrive in time: place the scan as before, where it fails db_missing and is retried
				// at the next pass, rather than keep it queued.
				in.NoDBWait = true
				d = Plan(in)
			}
		}
		if d.Drop != "" {
			p.dropped[it.ID] = holders
		}
		return d
	}
}

// offerDB acts on an item that waits for a DB (a rematch, D-10a, or a full scan no candidate holds a DB for): it
// offers the DB once to each agent the planner names, keeps the item, and gives up with stale_db when every one of
// them was offered tunnel.DBInstallWait ago and none is current. The planner places a full scan that gives up.
func (s *Service) offerDB(it *Item, d Decision) Decision {
	now := s.Clock.Now()
	var fresh []string
	expired := true
	s.mu.Lock()
	m := s.offers[it.ID]
	if m == nil {
		m = map[string]time.Time{}
		s.offers[it.ID] = m
	}
	for _, agent := range d.OfferDB {
		at, offered := m[agent]
		if !offered {
			m[agent] = now
			fresh = append(fresh, agent)
		}
		if !offered || now.Sub(at) < tunnel.DBInstallWait {
			expired = false
		}
	}
	s.mu.Unlock()
	for _, agent := range fresh {
		s.Hub.OfferDB(agent)
	}
	if expired {
		return Decision{Drop: ReasonStaleDB}
	}
	return Decision{Wait: true}
}

func (s *Service) busyAgents(id ItemID) map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.busy[id])
}

func (s *Service) markBusy(id ItemID, agent string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy[id] == nil {
		s.busy[id] = map[string]bool{}
	}
	s.busy[id][agent] = true
}

// clearBusy forgets the agents that answered busy: they are tried again from this tick on (D-13).
func (s *Service) clearBusy() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.busy)
}

// FirstFetchWait bounds how long a full scan waits for the mirror's first DB (Decision.AwaitMirror): the scheduler's
// first round after scanning is turned on starts within DefaultJitter, and the download takes minutes. The DB push
// that follows has its own bound, tunnel.DBInstallWait, counted from the offer.
const FirstFetchWait = 30 * time.Minute

// fetchWaited records when item id began to wait for the mirror's first DB and reports whether it has waited
// FirstFetchWait.
func (s *Service) fetchWaited(id ItemID) bool {
	now := s.Clock.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	since, ok := s.fetching[id]
	if !ok {
		s.fetching[id] = now
		return false
	}
	return now.Sub(since) >= FirstFetchWait
}

// forget drops what the service keeps about an item that ended.
func (s *Service) forget(id ItemID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.busy, id)
	delete(s.offers, id)
	delete(s.fetching, id)
	delete(s.groups, id)
}

// prune drops what the service keeps about items the queue no longer holds: a cancel takes an item away
// without telling the service.
func (s *Service) prune() {
	s.mu.Lock()
	var ids []ItemID
	for id := range s.busy {
		ids = append(ids, id)
	}
	for id := range s.offers {
		ids = append(ids, id)
	}
	for id := range s.fetching {
		ids = append(ids, id)
	}
	for id := range s.groups {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	for _, id := range ids {
		if !s.queue.Has(id) {
			s.forget(id)
		}
	}
}

// drop ends an item the planner dropped (D-12): its reason is recorded on the key's header, or on the failure row
// of each holder whose key is not known, and its waiters are told. A re-match is not a failure of the result: it
// records nothing, except that one that no holder can take marks the stored result stale (D-10, D-10a).
func (s *Service) drop(ctx context.Context, p *pass, step Step) {
	it, reason := step.Item, step.Dropped
	keys := s.storedKeys(step.ID)
	defer s.forget(step.ID)
	out := Outcome{State: StateUnscannable, Code: reason}
	switch {
	case reason == ReasonResolved:
		// Nothing failed: what was left to export resolves through an alias now.
		out = Outcome{State: StateSkipped, Code: reason}
		if len(keys) > 0 {
			out = Outcome{State: StateScanned}
		}
		out = withKeys(out, keys)
	case it.Mode == ModeRematch:
		out.State = StateSkipped
		// With no holder that can re-match it, the result stays as it is, marked stale_db until one exists (D-10).
		// The one exception is a re-match no agent speaks: the caller falls back to a full scan, which replaces it.
		if reason != ReasonRematchUnsupported && it.Target.Key != nil {
			if err := s.Store.SetStaleDB(ctx, ResultRef{Key: *it.Target.Key, Scope: it.Scope}, true); err != nil {
				s.Log.Warn("could not mark a result as waiting for a current DB", "err", err)
			}
		}
	default:
		s.recordDrop(ctx, p, it, reason)
		out = withKeys(out, keys)
	}
	notify(step.Waiters, Event{Kind: EventOutcome, Outcome: out})
}

// recordDrop records an unscannable item: on the header of its key, or, for content whose key is not known, on
// the failure row of each distinct holder it was planned from.
func (s *Service) recordDrop(ctx context.Context, p *pass, it *Item, reason string) {
	now := s.Clock.Now()
	if it.Target.Key != nil {
		env := ""
		if envs := it.Envs(); len(envs) > 0 {
			env = envs[0]
		}
		err := s.Store.RecordAttempt(ctx, Attempt{
			Key: *it.Target.Key, Scope: it.Scope, EnvID: env, Code: reason, At: now, Next: NextAttempt(reason, 0, now),
			Limits: LimitsString(s.policy(env).Limits), Unscannable: true,
		})
		if err != nil {
			s.Log.Warn("could not record an unscannable item", "err", err)
		}
		return
	}
	seen := map[[2]string]bool{}
	for _, h := range p.dropped[it.ID] {
		ref := [2]string{h.InspectID, h.Platform}
		if h.InspectID == "" || h.Platform == "" || seen[ref] {
			continue
		}
		seen[ref] = true
		err := s.Store.RecordFailure(ctx, Failure{
			Scope: it.Scope, InspectID: h.InspectID, Platform: h.Platform, EnvID: h.EnvID, Code: reason,
			At: now, Next: NextAttempt(reason, 0, now), Limits: LimitsString(s.policy(h.EnvID).Limits),
		})
		if err != nil {
			s.Log.Warn("could not record an unscannable holder", "err", err)
		}
	}
}

// LimitsString is the form of an environment's limits that a failure is recorded under, so that a change of
// limits is told from the same limits (D-15).
func LimitsString(l Limits) string {
	return fmt.Sprintf("mem=%d;cpu=%d;img=%d;budget=%d", l.MemoryBytes, l.NanoCPUs, l.MaxImageBytes, l.BudgetSeconds)
}

// verdict is how one run of an item ended: put it back, or end it with an outcome.
type verdict struct {
	requeue bool
	// agent is excluded from the item when it is put back; count adds one attempt (D-14).
	agent string
	count bool
	// busy is the agent that answered busy: it is skipped for the item until the next tick (D-13).
	busy    string
	outcome Outcome
	// after are requests to submit once the item has ended or been put back, which could not be queued while it ran.
	after []Request
}

// work runs one placed item: the scan or rematch through the hub, then ingest, then the end of the item.
func (s *Service) work(ctx context.Context, step Step, h Holder) {
	defer s.wg.Done()
	defer s.kickNow()
	notify(step.Waiters, Event{Kind: EventProgress, Progress: Progress{State: ProgressAssigned, NodeID: step.Assignment.NodeID}})
	v := s.execute(ctx, step, h)
	defer func() {
		for _, req := range v.after {
			s.Submit(req)
		}
	}()
	if v.requeue {
		if v.busy != "" {
			s.markBusy(step.ID, v.busy)
		}
		if _, ok := s.queue.Requeue(step.ID, v.agent, v.count); !ok {
			s.forget(step.ID)
			return
		}
		notify(step.Waiters, Event{Kind: EventProgress, Progress: Progress{State: ViewQueued}})
		return
	}
	out := withKeys(v.outcome, s.storedKeys(step.ID))
	s.forget(step.ID)
	ws, followUps, _ := s.queue.Finish(step.ID)
	notify(ws, Event{Kind: EventOutcome, Outcome: out})
	// A full scan that joined a running re-match is queued now: the re-match could not serve it (D-11, D-03a).
	for _, req := range followUps {
		s.Submit(req)
	}
}

// recordable reports whether a failed item's code is written to the backoff: a benign outcome is no failure,
// and a store error or an invalid request says nothing about the content.
func recordable(code string) bool {
	return ClassOf(code) != ClassBenign && code != CodeStoreError && code != CodeInvalidRequest
}

// recordFailure writes the backoff of an item that failed (D-15): on the header of its key when the key was
// known, else on the failure row of the holder that exported. attempts is the number of tries that ended with
// the agent gone; a content-bound failure counts the ones in a row instead, so that the wait doubles.
func (s *Service) recordFailure(ctx context.Context, it *Item, a Assignment, h Holder, code string, attempts int, scannerVersion, limits string) {
	now := s.Clock.Now()
	content := ClassOf(code) == ClassContent
	if a.Expected != nil {
		n := attempts
		if content {
			n = 1
			if prev, ok, err := s.Store.ResultFor(ctx, *a.Expected, it.Scope); err == nil && ok && ClassOf(prev.LastError) == ClassContent {
				n = prev.Attempts + 1
			}
		}
		err := s.Store.RecordAttempt(ctx, Attempt{
			Key: *a.Expected, Scope: it.Scope, EnvID: a.EnvID, Code: code, At: now, Next: NextAttempt(code, n, now),
			Attempts: n, ScannerVersion: scannerVersion, Limits: limits,
		})
		if err != nil {
			s.Log.Warn("could not record a failed scan", "err", err)
		}
		return
	}
	if h.InspectID == "" || h.Platform == "" {
		return
	}
	n := attempts
	if content {
		n = 1
		if prev, ok, err := s.Store.FailureFor(ctx, it.Scope, h.InspectID, h.Platform); err == nil && ok && ClassOf(prev.Code) == ClassContent {
			n = prev.Attempts + 1
		}
	}
	err := s.Store.RecordFailure(ctx, Failure{
		Scope: it.Scope, InspectID: h.InspectID, Platform: h.Platform, EnvID: a.EnvID, Code: code, At: now,
		Next: NextAttempt(code, n, now), Attempts: n, ScannerVersion: scannerVersion, Limits: limits,
	})
	if err != nil {
		s.Log.Warn("could not record a failed scan", "err", err)
	}
}

// clampBudget keeps a time budget in seconds within 0 to MaxBudgetSeconds. A stored policy is validated on save, but
// the conversion to a time.Duration must not rely on that: a value past about 9.2e9 s would wrap negative, and the
// hard deadline would fire at once for every scan (D-14).
func clampBudget(seconds int64) int64 {
	return min(max(seconds, 0), MaxBudgetSeconds)
}

// execute sends the item to its agent and ingests what comes back.
func (s *Service) execute(ctx context.Context, step Step, h Holder) verdict {
	it, a := step.Item, step.Assignment
	pol := s.policy(a.EnvID)
	limits := LimitsString(pol.Limits)
	scannerVersion := ""

	fail := func(code, detail string, attempts int) verdict {
		// A re-match that fails says nothing about the result it was to refresh, which has no problem: no backoff
		// goes on its header, or it would hold back the full scan a revoked or inventory-less result needs (D-11,
		// D-15). The re-match's own pacing (D-10) is what limits its retries.
		if recordable(code) && it.Mode != ModeRematch {
			s.recordFailure(ctx, it, a, h, code, attempts, scannerVersion, limits)
		}
		return verdict{outcome: Outcome{State: StateFailed, Code: code, Detail: detail}}
	}
	// gone is an agent that went away under the item: another holder gets it, until MaxAttempts tries are spent
	// (D-14). A scan is a read, so retrying it is safe.
	gone := func(detail string) verdict {
		if n := it.Attempts + 1; n >= MaxAttempts {
			return fail(CodeAgentGone, detail, n)
		}
		return verdict{requeue: true, agent: a.AgentID, count: true}
	}
	busy := verdict{requeue: true, busy: a.AgentID}

	view, ok := s.Hub.ScanView(a.AgentID)
	if !ok {
		return gone("the agent has no live session")
	}
	scannerVersion = view.Facts.ScannerVersion

	req := scanwire.ScanRequest{JobID: s.NewJobID(), BudgetSeconds: int(clampBudget(pol.Limits.BudgetSeconds))}
	if l := pol.Limits; l.MemoryBytes != 0 || l.NanoCPUs != 0 || l.MaxImageBytes != 0 {
		req.Limits = &scanwire.Limits{MemoryBytes: l.MemoryBytes, NanoCPUs: l.NanoCPUs, MaxImageBytes: l.MaxImageBytes}
	}
	call := tunnel.ScanCall{Request: req}
	switch {
	case it.Mode == ModeRematch && it.Target.Key != nil:
		res, found, err := s.Store.ResultFor(ctx, *it.Target.Key, it.Scope)
		if err != nil {
			return fail(CodeStoreError, err.Error(), 0)
		}
		if found && res.SourceRevoked {
			// Its inventory came from a revoked agent: no other agent is sent it, and a full scan replaces the
			// result (D-03, D-11.3).
			return verdict{outcome: Outcome{State: StateSkipped, Code: ReasonRematchUnsupported, Detail: "the stored result's source was revoked"}}
		}
		var inv []byte
		var sum string
		if found {
			if inv, sum, _, err = s.Store.Inventory(ctx, res.ID); err != nil {
				return fail(CodeStoreError, err.Error(), 0)
			}
		}
		if len(inv) == 0 {
			return verdict{outcome: Outcome{State: StateSkipped, Code: ReasonRematchUnsupported, Detail: "the stored result has no inventory"}}
		}
		// The hub computes a fresh checksum for the end frame, which would hide a blob that changed at rest: it is
		// checked against the one stored with it, and a blob that fails is not sent (a full scan replaces it).
		if got := sha256.Sum256(inv); !strings.EqualFold(hex.EncodeToString(got[:]), sum) {
			return verdict{outcome: Outcome{State: StateSkipped, Code: ReasonRematchUnsupported, Detail: "the stored inventory does not match its checksum"}}
		}
		call.Request.Mode = scanwire.ModeRematch
		call.Request.ConfigDigest, call.Request.Platform = it.Target.Key.Digest, it.Target.Key.Platform
		call.Inventory = inv
	default:
		call.Request.Image, call.Request.Platform = a.Image, a.Platform
	}
	call.Progress = func(p scanwire.ScanProgress) {
		notify(step.Waiters, Event{Kind: EventProgress, Progress: Progress{State: p.State, QueuePosition: p.QueuePosition, Bytes: p.Bytes, NodeID: a.NodeID}})
	}

	// The hard deadline is on the injected clock: the budget and two minutes, and no longer (D-14, T-32-26).
	// The timer is armed before the request is sent, so a test that sees the request knows it is armed.
	budget := time.Duration(clampBudget(int64(call.Request.BudgetSeconds))) * time.Second
	if budget <= 0 {
		budget = scanwire.DefaultBudgetSeconds * time.Second
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	deadline := s.Clock.After(budget + deadlineSlack)
	var timedOut atomic.Bool
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-deadline:
			timedOut.Store(true)
			cancel()
		case <-stop:
		case <-runCtx.Done():
		}
	}()

	out, err := func() (tunnel.ScanOutcome, error) {
		if call.Request.Mode != scanwire.ModeRematch {
			// The image is under export from here until the request returns (D-21).
			s.inflight.Add(a.EnvID, a.NodeID, a.Image)
			defer s.inflight.Remove(a.EnvID, a.NodeID, a.Image)
		}
		return s.Hub.RunScan(runCtx, a.AgentID, call)
	}()
	switch {
	case timedOut.Load():
		return gone("the scan passed its deadline")
	case ctx.Err() != nil:
		// The server is stopping: nothing is recorded, nothing was wrong with the content.
		return verdict{outcome: Outcome{State: StateCancelled}}
	case errors.Is(err, tunnel.ErrBusy):
		return busy
	case errors.Is(err, tunnel.ErrScanUnsupported):
		return verdict{requeue: true, agent: a.AgentID}
	case errors.Is(err, tunnel.ErrInvalidScanRequest):
		return fail(CodeInvalidRequest, err.Error(), 0)
	case err != nil:
		// ErrAgentGone, ErrScanIncomplete and any other end of the stream without a result.
		return gone(err.Error())
	}
	switch code := out.Result.Error; code {
	case "":
	case scanwire.ErrBusy:
		return busy
	case scanwire.ErrImageGone:
		// Benign (D-15, D-21): another holder of the content takes the item, else it is skipped; nothing is stored.
		if s.otherHolder(ctx, it, a.AgentID) {
			return verdict{requeue: true, agent: a.AgentID}
		}
		return verdict{outcome: Outcome{State: StateSkipped, Code: code, Detail: "image removed"}}
	case scanwire.ErrStopped:
		if !s.policy(a.EnvID).Enabled {
			return verdict{outcome: Outcome{State: StateCancelled, Code: code, Detail: "scanning is off for the environment"}}
		}
		return gone("the agent stopped the scan")
	default:
		return fail(code, out.Result.Detail, 0)
	}

	if s.agentRevoked(a.AgentID) {
		// Revoked while the scan ran: its report is not stored as a trusted agent's; another holder scans it (D-03).
		return gone("the agent was revoked while the scan ran")
	}
	job := Job{
		EnvID: a.EnvID, AgentID: a.AgentID, NodeID: a.NodeID, Scope: it.Scope, Mode: it.Mode, Expected: a.Expected,
		RequestPlatform: a.Platform, EngineAPI: h.EngineAPI, Holder: h, ScannerDigest: view.Facts.ScannerDigest, Limits: limits,
	}
	res, err := s.Ingest.Ingest(ctx, job, out)
	switch {
	case err != nil && !errors.Is(err, ErrAudit):
		if ctx.Err() != nil {
			return verdict{outcome: Outcome{State: StateCancelled}}
		}
		return fail(CodeStoreError, err.Error(), 0)
	case res.Code == CodeStaleDB:
		if it.Target.Key != nil {
			if err := s.Store.SetStaleDB(ctx, ResultRef{Key: *it.Target.Key, Scope: it.Scope}, true); err != nil {
				s.Log.Warn("could not mark a result as waiting for a current DB", "err", err)
			}
		}
		return verdict{outcome: Outcome{State: StateSkipped, Code: res.Code, Detail: res.Detail}}
	case res.Code == CodeSourceRevoked:
		// The result was revoked while the re-match ran: nothing is stored, and the full scan the fallback asks for
		// replaces it (D-11.3).
		return verdict{outcome: Outcome{State: StateSkipped, Code: ReasonRematchUnsupported, Detail: res.Detail}}
	case res.Code != "":
		return fail(res.Code, res.Detail, 0)
	}
	if res.Stored && s.OnStored != nil {
		s.OnStored(res.Key, it.Scope)
	}
	var after []Request
	if s.agentRevoked(a.AgentID) {
		// The agent was revoked between the check above and the store: the revoke's marking may have run before this
		// result was written, so it is marked now.
		after = s.storedFromRevoked(ctx, it, a, res.Key)
	}
	if it.Target.Key == nil {
		// Content whose key was not known: the report named it. Another inspect ID of the group may be left (D-04).
		keys := s.noteExport(it.ID, h.InspectID, res.Key)
		if s.hintRemains(ctx, it) {
			return verdict{requeue: true, after: after}
		}
		return verdict{outcome: withKeys(Outcome{State: StateScanned}, keys), after: after}
	}
	return verdict{outcome: withKeys(Outcome{State: StateScanned}, []Key{res.Key}), after: after}
}

// freshPass is a pass that reads the holders again.
func freshPass() *pass {
	return &pass{holders: map[string][]Holder{}, failed: map[string]bool{}, dropped: map[ItemID][]Holder{}}
}

// hintRemains reports whether a hint item that has just had an export accepted still has a holder to export:
// one with its hint whose key still reports unknown against the alias table, and whose inspect ID it has not
// exported yet.
func (s *Service) hintRemains(ctx context.Context, it *Item) bool {
	holders, _, _ := s.matching(ctx, freshPass(), it)
	return len(holders) > 0
}

// otherHolder reports whether the item could be placed on a holder of another agent than the one that lost the
// image (or, for a rematch, that cannot take it now): the planner's answer for the item without that agent is
// anything but a drop. A wait counts, since a holder that is busy now will do.
func (s *Service) otherHolder(ctx context.Context, it *Item, agent string) bool {
	cp := *it
	cp.Exclude = maps.Clone(it.Exclude)
	if cp.Exclude == nil {
		cp.Exclude = map[string]bool{}
	}
	cp.Exclude[agent] = true
	holders, _, _ := s.matching(ctx, freshPass(), &cp)
	d := Plan(PlanInput{
		Item: &cp, Holders: holders, Facts: s.factsOf,
		Load: Load{PerAgent: map[string]int{}, PerEnv: map[string]int{}, RematchPerAgent: map[string]int{}},
		Caps: Caps{Env: MaxCap, Global: MaxCap, RematchGlobal: MaxCap}, Mirror: secondsMirror(s.Mirror),
		ScanOn: func(envID string) bool { return s.policy(envID).Enabled },
	})
	return d.Drop == ""
}
