// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/ianglennon/tierplan/internal/agents"
	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/janitor"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/internal/vulndb"
	"github.com/ianglennon/tierplan/internal/vulnscan"
)

// buildVulnScanPolicy builds the scan policy store and its in-memory cache (D-24) and loads the cache once. The
// tunnel hub reads an environment's scan setting from the cache, and the mirror's scheduler and the bell read
// whether any environment scans from it, so it is loaded before the hub reconciles any agent: a hub that asked an
// empty cache would answer "off" for an environment whose policy is on. A failed first load fails Build.
//
// The cache lists every environment, enabled or not, because a disabled environment's policy still decides whether
// its agents carry a scanner.
func buildVulnScanPolicy(ctx context.Context, st *store.Store, log *slog.Logger) (*vulnscan.PolicyStore, *vulnscan.PolicyCache, error) {
	policy := &vulnscan.PolicyStore{Q: st.Q, W: st.Write}
	cache := &vulnscan.PolicyCache{
		Store: policy,
		Envs:  func(ctx context.Context) ([]string, error) { return environmentIDs(ctx, st, false) },
		Log:   log,
	}
	if err := cache.Load(ctx); err != nil {
		return nil, nil, fmt.Errorf("load the scan policy: %w", err)
	}
	return policy, cache, nil
}

// environmentIDs lists the IDs of the environments, only the enabled ones when enabledOnly is set.
func environmentIDs(ctx context.Context, st *store.Store, enabledOnly bool) ([]string, error) {
	rows, err := st.RQ.ListEnvironments(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		if enabledOnly && row.Enabled == 0 {
			continue
		}
		ids = append(ids, row.ID)
	}
	return ids, nil
}

// vulnScanInputs are what the scan engine is built from.
type vulnScanInputs struct {
	Store   *store.Store
	Hub     *tunnel.Hub
	Holders vulnscan.HolderLister
	Jobs    *jobs.Hub
	// Audit receives the scan service's audit rows. Nil records none.
	Audit  *audit.Writer
	Policy *vulnscan.PolicyCache
	// Mirror gives the build time of the DB of a schema the mirror holds.
	Mirror func(schema int) (time.Time, bool)
	// MirrorPending says whether the mirror's first DB of a schema is on its way.
	MirrorPending func(schema int) bool
	// Events opens the merged event feed of an environment, as envs.Aggregator.EventRows does; the holder watch follows
	// each monitored environment's feed with it (D-16). Nil follows nothing.
	Events func(ctx context.Context, envID string) (backlog []dockerx.EventRow, ch <-chan dockerx.EventRow, cancel func())
	// Clock is the clock of every loop and of the result stamps. Nil means the wall clock.
	Clock stackops.Clock
	Log   *slog.Logger
}

// vulnScan is the scan service (phase 32) with the loops and hooks the server runs around it.
type vulnScan struct {
	store    *vulnscan.Store
	service  *vulnscan.Service
	onDemand *vulnscan.OnDemand
	viewer   *vulnscan.Viewer
	periodic *vulnscan.Periodic
	rematch  *vulnscan.Rematch
	revoker  *vulnscan.Revoker
	gc       vulnscan.GCDeps

	// The findings ledger (phase 33): the ignores and the alert store the routes write, the reconciler that keeps the
	// ledger and the bell's facts current, the watch that kicks it when an image's holders change, and the daily sweep.
	ignores     *vulnscan.IgnoreStore
	alerts      *vulnscan.AlertStore
	reconciler  *vulnscan.Reconciler
	holderWatch *vulnscan.HolderWatch
	sweep       vulnscan.AlertSweepDeps

	// holders and clock are what the gate is built from in wire; gate is the scan-before-switch gate (phase 35), nil until
	// wire is given the parts it needs.
	holders vulnscan.HolderLister
	clock   stackops.Clock
	gate    *vulnscan.Gate

	hub    *tunnel.Hub
	jobs   *jobs.Hub
	policy *vulnscan.PolicyCache
	log    *slog.Logger
}

// buildVulnScan builds the scan service, its on-demand starter, its read model, the periodic scheduler, the rematch
// loop, the revoke follower, the settings of the result sweep and the findings ledger's parts: the ignore and alert
// stores, the reconciler, the holder watch and the settings of the daily sweep. Nothing runs until start, and the
// cross-package hooks are set by wire.
func buildVulnScan(in vulnScanInputs) *vulnScan {
	log := in.Log
	if log == nil {
		log = slog.Default()
	}
	var now func() time.Time
	if in.Clock != nil {
		now = in.Clock.Now
	}
	// A nil *audit.Writer must not become a non-nil sink.
	var sink vulnscan.AuditSink
	if in.Audit != nil {
		sink = in.Audit
	}
	// A nil *audit.Writer must not become a non-nil sink here either.
	var txSink vulnscan.AuditTxSink
	if in.Audit != nil {
		txSink = in.Audit
	}
	st := vulnscan.NewStore(in.Store, now)
	ignores := &vulnscan.IgnoreStore{Q: in.Store.Q, W: in.Store.Write}
	alerts := &vulnscan.AlertStore{Q: in.Store.Q, W: in.Store.Write}
	ingest := &vulnscan.Ingester{Store: st, Audit: sink, Now: now, Mirror: in.Mirror, Log: in.Log}
	service := vulnscan.NewService(vulnscan.ServiceConfig{
		Store: st, Policy: in.Policy, Holders: in.Holders, Hub: in.Hub, Ingest: ingest, Mirror: in.Mirror, MirrorPending: in.MirrorPending, Clock: in.Clock, Log: in.Log,
	})
	v := &vulnScan{
		store:   st,
		service: service,
		onDemand: &vulnscan.OnDemand{
			Service: service, Store: st, Holders: in.Holders, Policy: in.Policy, Jobs: in.Jobs, Audit: sink, Log: in.Log,
		},
		viewer: &vulnscan.Viewer{Service: service, Store: st, Policy: in.Policy, Ignores: ignores, Now: now},
		periodic: &vulnscan.Periodic{
			Service: service, Store: st, Policy: in.Policy, Holders: in.Holders, Clock: in.Clock, Log: in.Log,
			Envs: func(ctx context.Context) ([]string, error) { return environmentIDs(ctx, in.Store, true) },
		},
		rematch: &vulnscan.Rematch{Service: service, Store: st, Policy: in.Policy, Clock: in.Clock, Log: in.Log},
		revoker: &vulnscan.Revoker{Store: st, Service: service, Policy: in.Policy, Audit: sink, Clock: in.Clock, Log: in.Log},
		gc:      vulnscan.GCDeps{Store: st, Clock: in.Clock, Log: in.Log},
		hub:     in.Hub, jobs: in.Jobs, policy: in.Policy, log: log,
		holders: in.Holders, clock: in.Clock,
		ignores: ignores, alerts: alerts,
	}
	// The ledger reconciler's first pass is the scheduler's, so an upgraded install whose holder set is incomplete at
	// start gets the pass its baseline waits for (D-16a); the scheduler is built above for that.
	v.reconciler = &vulnscan.Reconciler{
		Viewer: v.viewer, Store: alerts, Policy: in.Policy, Clock: in.Clock, Log: log, FirstPass: v.periodic.Enabled,
	}
	// A hook never blocks the scan service or the scheduler: each only records work for the reconciler (T-33-36).
	service.OnStored = v.onStored
	v.periodic.PassDone = v.reconciler.PassDone
	v.holderWatch = &vulnscan.HolderWatch{Subscribe: in.Events, Kick: v.reconciler.Kick, Clock: in.Clock, Log: log}
	v.sweep = vulnscan.AlertSweepDeps{
		Ignores: ignores, Alerts: alerts, Reconciler: v.reconciler, Policy: in.Policy, Audit: txSink, Clock: in.Clock, Log: log,
	}
	// The cache tells the service of every policy change, and the caps of the defaults are in force from the start;
	// both are in place before any loop runs.
	if in.Policy != nil {
		in.Policy.OnChange = v.onChange
		v.applyCaps()
	}
	return v
}

// vulnScanWiring are the other parts of the server the scan service is hooked into.
type vulnScanWiring struct {
	// Mirror is the DB mirror whose promotions wake the re-match loop. Nil hooks nothing.
	Mirror *vulndb.Mirror
	// Agents gets the revoke hook. Nil hooks nothing.
	Agents *agents.Service
	// Janitor learns which images the scan service is exporting. Nil hooks nothing.
	Janitor *janitor.Runner
	// Busy says whether a janitor run or an update check of the environment is going on (D-18).
	Busy func(envID string) bool

	// The scan-before-switch gate's server-side inputs (phase 35). The gate is built only when Nodes is set.
	// Nodes places and reads the environment's nodes, Clusters reads the swarm for an image that is on no node yet, Kind
	// answers the kind of an environment, Checker and Audit are used by the blocking plans.
	Nodes    vulnscan.GateNodes
	Clusters vulnscan.GateClusters
	Kind     func(ctx context.Context, envID string) (string, error)
	Checker  *rbac.Checker
	Audit    *audit.Writer
}

// wire sets every hook that joins the scan service to the rest of the server, before any loop starts.
func (v *vulnScan) wire(w vulnScanWiring) {
	if w.Mirror != nil {
		// The hub's offer of the DB comes first and the re-match after it, and the first is never replaced (Pitfall 8).
		first := w.Mirror.OnPromote
		if first == nil {
			first = v.hub.DBPromoted
		}
		w.Mirror.OnPromote = chainPromote(first, v.rematch.OnPromote)
	}
	if w.Agents != nil {
		// A revoked agent's results are marked and their keys queued again (D-03).
		w.Agents.WithRevokeHook(v.revoker.OnRevoked)
	}
	if w.Janitor != nil {
		// The janitor leaves an image alone while the scan service is exporting it (D-21).
		w.Janitor.Exporting = v.service.InFlight()
	}
	v.periodic.Busy = w.Busy
	if w.Nodes != nil {
		// A nil *audit.Writer or *rbac.Checker must not become a non-nil sink or checker: the gate records and checks
		// only when it has them.
		v.gate = &vulnscan.Gate{
			Service: v.service, Store: v.store, Holders: v.holders, Policies: v.policy, Viewer: v.viewer,
			Nodes: w.Nodes, Clusters: w.Clusters, Kind: w.Kind, Clock: v.clock, Log: v.log,
		}
		if w.Audit != nil {
			v.gate.Audit = w.Audit
		}
		if w.Checker != nil {
			v.gate.Checker = w.Checker
		}
	}
}

// scanGateOf is the gate as the stack operations and the image updates take it. It answers an interface that is nil, and
// not one holding a nil *vulnscan.Gate, when there is no gate, so a deploy's nil check sees that there is none.
func scanGateOf(v *vulnScan) stackops.ScanGate {
	if v == nil || v.gate == nil {
		return nil
	}
	return v.gate
}

// scanReviewOf is the gate as the deploy review takes it: the same gate, read-only. Like scanGateOf it answers an
// interface that is nil when there is no gate.
func scanReviewOf(v *vulnScan) api.ScanReview {
	if v == nil || v.gate == nil {
		return nil
	}
	return v.gate
}

// chainPromote calls each hook with the schema, in the order given. A nil hook is skipped.
func chainPromote(hooks ...func(schema int)) func(schema int) {
	return func(schema int) {
		for _, h := range hooks {
			if h != nil {
				h(schema)
			}
		}
	}
}

// start runs the scan service, the periodic scheduler, the re-match loop, the revoke reconcile and the result sweep on go until bg ends
// (D-14, D-25). Each ends when bg does, so the server's shutdown waits for all of them.
func (v *vulnScan) start(bg context.Context, goFn func(func())) {
	goFn(func() { v.service.Run(bg) })
	goFn(func() { v.periodic.Run(bg) })
	goFn(func() { v.rematch.Run(bg) })
	// The results of agents revoked while the server was down, or whose marking failed, are marked at start and then
	// at intervals (D-03).
	goFn(func() { v.revoker.Run(bg) })
	goFn(func() { vulnscan.RunGC(bg, v.gc) })
	// The findings ledger: the reconciler starts with a reconcile of every scanning environment, the holder watch kicks it
	// when what an environment holds changes, and the sweep audits expired ignores and prunes once a day (D-16).
	goFn(func() { v.reconciler.Run(bg) })
	goFn(func() { v.holderWatch.Run(bg) })
	goFn(func() { vulnscan.RunAlertSweep(bg, v.sweep) })
}

// onStored is the scan service's OnStored: a result that was stored changes what the environment's images show, so the
// ledger of its environment is reconciled, and one stored in the shared scope serves every scanning environment (D-16).
// It only records work and never blocks.
func (v *vulnScan) onStored(_ vulnscan.Key, scope vulnscan.Scope) {
	if scope.IsShared() {
		v.reconciler.KickAll()
		return
	}
	v.reconciler.Kick(string(scope))
}

// agentSessionStarted is the envs service's session watcher: it runs on every agent session that becomes ready, a second
// agent of an environment and a reconnect included. After a TierPlan restart the reconciler's opening pass runs before
// the agents reconnect and sees an empty holder set, so a reconnect must not wait for the next stored result, a policy
// change or the daily sweep (IN-05, D-15). It only records work, and the reconciler coalesces it over its window.
func (v *vulnScan) agentSessionStarted(envID string) {
	v.reconciler.Kick(envID)
}

// policyReloadTimeout bounds the policy cache reload after a committed save (AP-04).
const policyReloadTimeout = 30 * time.Second

// changed is the hook the API runs after a committed policy write: it reloads the policy cache, which tells onChange of
// each environment whose policy changed, and then applies the queue caps of the defaults (D-19, D-24). A failed reload
// keeps the policy as it was and is logged. The write is already committed when this runs, so the reload does not
// follow the request: a client that goes away or a request deadline must not leave the cache on the old policy while
// the database holds the new one. It runs on a context that keeps the request's values but not its cancellation, with
// a deadline of its own.
func (v *vulnScan) changed(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), policyReloadTimeout)
	defer cancel()
	if err := v.policy.Load(ctx); err != nil {
		v.log.Warn("vulnscan: reload the scan policy after a change", "err", err)
		return
	}
	v.applyCaps()
}

// onChange follows one environment whose effective scan policy changed (D-19, D-24). The cache calls it after each Load,
// outside its lock, so nothing here reads the database or waits on an agent. An environment whose scanning turned off has
// its waiting items cancelled, a scan that is running finishes and is stored (D-20), and its agents are told to remove
// their scanner; one whose scanning turned on has its agents offered the DB and gets a first pass within the jitter window
// instead of waiting for its slot.
func (v *vulnScan) onChange(c vulnscan.Change) {
	switch {
	case c.Before.Enabled && !c.After.Enabled:
		v.service.CancelEnv(c.EnvID)
		v.hub.ReconcileScanEnv(c.EnvID)
	case !c.Before.Enabled && c.After.Enabled:
		v.hub.ReconcileScanEnv(c.EnvID)
		v.periodic.Enabled(c.EnvID)
	}
	// Any change of the effective policy (the thresholds, scanning on or off) changes what the bell holds (D-16).
	v.reconciler.Kick(c.EnvID)
}

// applyCaps hands the queue the caps of the instance defaults (D-13, D-10): how many scans run at once in one environment
// and everywhere, and how many re-matches run at once.
func (v *vulnScan) applyCaps() {
	d := v.policy.Defaults()
	v.service.SetCaps(vulnscan.Caps{Env: d.EnvCap, Global: d.GlobalCap, RematchGlobal: d.RematchConcurrency})
}

// apiDeps completes the dependencies of the scan routes with the read model, the starter and the jobs hub.
func (v *vulnScan) apiDeps(base api.VulnScanDeps) api.VulnScanDeps {
	base.Images = v.viewer
	base.Findings = v.viewer
	base.OnDemand = v.onDemand
	base.Jobs = v.jobs
	base.Ignores = v.ignores
	base.Alerts = v.alerts
	base.AlertsChanged = v.alertsChanged
	base.Location = v.periodic.Location()
	return base
}

// alertsChanged is the hook the API runs after a committed change of an ignore: the environment it concerns is
// reconciled, and every scanning environment for an ignore of all environments, which the API names with "" (D-16).
func (v *vulnScan) alertsChanged(envID string) {
	if envID == "" {
		v.reconciler.KickAll()
		return
	}
	v.reconciler.Kick(envID)
}

// findingsBellDeps are the reads of the environment bell's findings items (D-16d): whether an environment's scan setting
// is on, from the policy cache, and the ledger's facts with each environment's current ignores, thresholds and mutes
// applied at the read, so an ignore leaves the bell at once and not after the coalesce (SC4).
func (v *vulnScan) findingsBellDeps() *api.VulnFindingsBellDeps {
	return &api.VulnFindingsBellDeps{
		ScanOn: func(envID string) bool { return v.policy.Effective(envID).Enabled },
		Facts:  v.reconciler.BellFacts,
	}
}

// activeChecker says whether an update check of an environment is going on; *updates.Checker is one.
type activeChecker interface {
	Active(envID string) bool
}

// busyFor is the scheduler's Busy (D-18): true while any update check of the environment is in progress, scheduled or
// asked for, or a janitor run of it is running in the jobs hub, scheduled or asked for.
func busyFor(checker activeChecker, hub *jobs.Hub) func(envID string) bool {
	return func(envID string) bool {
		if checker != nil && checker.Active(envID) {
			return true
		}
		if hub == nil {
			return false
		}
		return len(hub.List(func(j jobs.Job) bool {
			return j.Kind == janitor.JobKind && j.EnvID == envID && !j.Finished()
		})) > 0
	}
}
