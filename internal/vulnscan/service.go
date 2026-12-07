// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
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

var (
	_ ScanHub      = (*tunnel.Hub)(nil)
	_ HolderLister = (*HolderSource)(nil)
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
	// Clock is the clock of the tick and of the hard deadline; nil means the wall clock.
	Clock stackops.Clock
	// Tick is how often the waiting items are planned again; zero means DefaultTick.
	Tick time.Duration
	Log  *slog.Logger
	// NewJobID makes the job ID of a request; nil means a UUIDv7.
	NewJobID func() string
}

// Service is the scan service's engine (D-12, D-13): a dispatcher that plans each queued item late, onto a live
// holder, runs it through the hub, ingests the outcome and tells the item's waiters. It keeps nothing in the
// database about what is queued or scanning (D-14), and a scan never takes the environment operation lock.
type Service struct {
	ServiceConfig

	queue *Queue
	kick  chan struct{}
	wid   atomic.Uint64
	wg    sync.WaitGroup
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
	return &Service{ServiceConfig: cfg, queue: NewQueue(caps), kick: make(chan struct{}, 1)}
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

// CancelEnv takes every waiter of the environment off the items, ends them cancelled and returns how many
// there were. A scan that is running finishes and is stored (D-20, D-24).
func (s *Service) CancelEnv(envID string) int {
	removed := s.queue.CancelEnv(envID)
	notify(removed, Event{Kind: EventOutcome, Outcome: Outcome{State: StateCancelled}})
	return len(removed)
}

// Live lists the items queued or scanning that concern an environment, from memory (D-14).
func (s *Service) Live(envID string) []ItemView { return s.queue.Snapshot(envID) }

// SetCaps replaces the queue's caps (D-13) and wakes the dispatcher.
func (s *Service) SetCaps(c Caps) {
	s.queue.SetCaps(c)
	s.kickNow()
}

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
			s.dispatch(ctx)
			tick = s.Clock.After(s.Tick)
		}
	}
}

// pass is what one run of the dispatcher memoises: the holders of each environment, which it reads once.
type pass struct {
	holders map[string][]Holder
	failed  map[string]bool
}

func (s *Service) holdersOf(ctx context.Context, p *pass, envID string) []Holder {
	if hs, ok := p.holders[envID]; ok {
		return hs
	}
	hs, err := s.Holders.Holders(ctx, envID)
	if err != nil {
		s.Log.Warn("could not list the holders of an environment for a scan", "environment_id", envID, "err", err)
		p.failed[envID] = true
		hs = nil
	}
	p.holders[envID] = hs
	return hs
}

// dispatch places every waiting item that can be placed now, and ends the ones the planner drops.
func (s *Service) dispatch(ctx context.Context) {
	p := &pass{holders: map[string][]Holder{}, failed: map[string]bool{}}
	for ctx.Err() == nil {
		step, ok := s.queue.Next(s.planner(ctx, p))
		if !ok {
			return
		}
		if step.Dropped != "" {
			s.drop(ctx, step)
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
// those whose key resolves to it, for a hint item those with the hint whose key is still unknown. failed is
// true when an environment's holders could not be read.
func (s *Service) matching(ctx context.Context, p *pass, it *Item) (match []Holder, failed bool) {
	for _, env := range s.candidateEnvs(it) {
		hs := s.holdersOf(ctx, p, env)
		failed = failed || p.failed[env]
		for _, h := range hs {
			k, known, err := s.ResolveHolder(ctx, env, h)
			if err != nil {
				s.Log.Warn("could not resolve the key of a holder", "environment_id", env, "err", err)
				failed = true
				continue
			}
			switch {
			case it.Target.Key != nil:
				if known && k == *it.Target.Key {
					match = append(match, h)
				}
			case h.Hint != "" && h.Hint == it.Target.Hint && !known:
				match = append(match, h)
			}
		}
	}
	return match, failed
}

// factsOf is the planner's view of an agent: the facts it reported and the DB it holds now.
func (s *Service) factsOf(agentID string) (AgentFacts, bool) {
	v, ok := s.Hub.ScanView(agentID)
	if !ok {
		return AgentFacts{}, false
	}
	f := v.Facts
	return AgentFacts{Facts: &f, DBBuiltAt: v.DB.BuiltAt, DBSchema: v.DB.Schema}, true
}

// planner is the function Queue.Next calls for each waiting item: it computes the item's candidate holders
// live and asks Plan (D-12, late binding).
func (s *Service) planner(ctx context.Context, p *pass) func(*Item, Load) Decision {
	return func(it *Item, load Load) Decision {
		holders, failed := s.matching(ctx, p, it)
		if len(holders) == 0 && failed {
			// An environment could not be read: that says nothing about the content.
			return Decision{Wait: true}
		}
		return Plan(PlanInput{
			Item: it, Holders: holders, Facts: s.factsOf, Load: load, Caps: s.queue.Caps(), Mirror: s.Mirror,
			ScanOn: func(envID string) bool { return s.policy(envID).Enabled },
		})
	}
}

// drop ends an item the planner dropped.
func (s *Service) drop(_ context.Context, step Step) {
	notify(step.Waiters, Event{Kind: EventOutcome, Outcome: Outcome{State: StateUnscannable, Code: step.Dropped}})
}

// LimitsString is the form of an environment's limits that a failure is recorded under, so that a change of
// limits is told from the same limits (D-15).
func LimitsString(l Limits) string {
	return fmt.Sprintf("mem=%d;cpu=%d;img=%d;budget=%d", l.MemoryBytes, l.NanoCPUs, l.MaxImageBytes, l.BudgetSeconds)
}

// verdict is how one run of an item ended: put it back, or end it with an outcome.
type verdict struct {
	requeue bool
	agent   string
	count   bool
	outcome Outcome
}

// work runs one placed item: the scan or rematch through the hub, then ingest, then the end of the item.
func (s *Service) work(ctx context.Context, step Step, h Holder) {
	defer s.wg.Done()
	defer s.kickNow()
	notify(step.Waiters, Event{Kind: EventProgress, Progress: Progress{State: ProgressAssigned}})
	v := s.execute(ctx, step, h)
	if v.requeue {
		s.queue.Requeue(step.ID, v.agent, v.count)
		return
	}
	ws, _ := s.queue.Done(step.ID)
	notify(ws, Event{Kind: EventOutcome, Outcome: v.outcome})
}

// execute sends the item to its agent and ingests what comes back.
func (s *Service) execute(ctx context.Context, step Step, h Holder) verdict {
	it, a := step.Item, step.Assignment
	pol := s.policy(a.EnvID)
	view, ok := s.Hub.ScanView(a.AgentID)
	if !ok {
		return verdict{outcome: Outcome{State: StateFailed, Code: CodeAgentGone}}
	}

	req := scanwire.ScanRequest{JobID: s.NewJobID(), BudgetSeconds: int(pol.Limits.BudgetSeconds)}
	if l := pol.Limits; l.MemoryBytes != 0 || l.NanoCPUs != 0 || l.MaxImageBytes != 0 {
		req.Limits = &scanwire.Limits{MemoryBytes: l.MemoryBytes, NanoCPUs: l.NanoCPUs, MaxImageBytes: l.MaxImageBytes}
	}
	call := tunnel.ScanCall{Request: req}
	switch {
	case it.Mode == ModeRematch && it.Target.Key != nil:
		res, found, err := s.Store.ResultFor(ctx, *it.Target.Key, it.Scope)
		if err != nil {
			return verdict{outcome: Outcome{State: StateFailed, Code: CodeStoreError, Detail: err.Error()}}
		}
		var inv []byte
		if found {
			inv, _, _, err = s.Store.Inventory(ctx, res.ID)
			if err != nil {
				return verdict{outcome: Outcome{State: StateFailed, Code: CodeStoreError, Detail: err.Error()}}
			}
		}
		if len(inv) == 0 {
			return verdict{outcome: Outcome{State: StateSkipped, Code: ReasonRematchUnsupported, Detail: "the stored result has no inventory"}}
		}
		call.Request.Mode = scanwire.ModeRematch
		call.Request.ConfigDigest, call.Request.Platform = it.Target.Key.Digest, it.Target.Key.Platform
		call.Inventory = inv
	default:
		call.Request.Image, call.Request.Platform = a.Image, a.Platform
	}
	call.Progress = func(p scanwire.ScanProgress) {
		notify(step.Waiters, Event{Kind: EventProgress, Progress: Progress{State: p.State, QueuePosition: p.QueuePosition, Bytes: p.Bytes}})
	}

	out, err := s.Hub.RunScan(ctx, a.AgentID, call)
	if err != nil {
		if ctx.Err() != nil {
			return verdict{outcome: Outcome{State: StateCancelled}}
		}
		return verdict{outcome: Outcome{State: StateFailed, Code: CodeAgentGone, Detail: err.Error()}}
	}
	if code := out.Result.Error; code != "" {
		return verdict{outcome: Outcome{State: StateFailed, Code: code, Detail: out.Result.Detail}}
	}

	job := Job{
		EnvID: a.EnvID, AgentID: a.AgentID, NodeID: a.NodeID, Scope: it.Scope, Mode: it.Mode, Expected: a.Expected,
		RequestPlatform: a.Platform, Holder: h, ScannerDigest: view.Facts.ScannerDigest, Limits: LimitsString(pol.Limits),
	}
	res, err := s.Ingest.Ingest(ctx, job, out)
	switch {
	case err != nil && !errors.Is(err, ErrAudit):
		if ctx.Err() != nil {
			return verdict{outcome: Outcome{State: StateCancelled}}
		}
		return verdict{outcome: Outcome{State: StateFailed, Code: CodeStoreError, Detail: err.Error()}}
	case res.Code != "":
		return verdict{outcome: Outcome{State: StateFailed, Code: res.Code, Detail: res.Detail}}
	}
	keys := []Key{res.Key}
	return verdict{outcome: Outcome{State: StateScanned, Stored: true, Key: &keys[0], Keys: slices.Clone(keys)}}
}
