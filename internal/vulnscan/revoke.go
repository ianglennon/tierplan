// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/stackops"
)

// revokeTimeout bounds the background work one revoke starts (T-32-34).
const revokeTimeout = 2 * time.Minute

// DefaultReconcileEvery is how often Run looks for results of revoked agents that the revoke hook did not mark.
const DefaultReconcileEvery = 15 * time.Minute

// Revoker is what follows the revoke of an agent (D-03, SCAN-04). A result is only as trustworthy as the agent that
// produced it, so every result a revoked or retired agent produced is marked source_revoked, audited once per agent,
// and its key is queued for a full scan on another holder at on-demand priority. The marked result stays readable,
// marked, until that scan replaces it (Store.Save clears the mark).
//
// Wire OnRevoked as agents.Service.WithRevokeHook. The agents package knows nothing of scanning: the revoke path
// calls the hook and goes on.
type Revoker struct {
	Store *Store
	// Service takes the scans the marked results are queued for. Nil queues none.
	Service *Service
	// Policy says which environments may scan the content again (D-03). Nil queues none.
	Policy *PolicyCache
	// Audit receives one vuln.result_source_revoked row per agent. Nil records none.
	Audit AuditSink
	// Log receives what the revoker could not do. Nil means slog.Default().
	Log *slog.Logger
	// Done, when set, is called when the background work of one OnRevoked has ended, whatever its outcome. It is the
	// seam a test waits on instead of sleeping.
	Done func()
	// Clock is the time Run's timer runs on. Nil means the wall clock.
	Clock stackops.Clock
	// Every is the period of Run's reconcile. Zero means DefaultReconcileEvery.
	Every time.Duration
	// Reconciled, when set, is called after each reconcile of Run with the number of results it marked. It is the
	// seam a test waits on instead of sleeping.
	Reconciled func(marked int)
}

func (r *Revoker) log() *slog.Logger {
	if r.Log != nil {
		return r.Log
	}
	return slog.Default()
}

// OnRevoked is told that agentIDs of envID were revoked. It returns at once and never fails the revoke (T-32-34): the
// work runs on a goroutine with a bounded context of its own. In one transaction it marks every result those agents
// produced; it then writes one audit row per agent, in the order given, with the number of results and of scans
// queued; and it submits each marked key for a full scan at PriorityOnDemand in the result's scope. The queue
// de-duplicates a key more than one agent produced.
func (r *Revoker) OnRevoked(envID string, agentIDs []string) {
	ids := cleanAgents(agentIDs)
	if len(ids) == 0 {
		if r.Done != nil {
			r.Done()
		}
		return
	}
	if r.Service != nil {
		// Told before the marking starts, so a scan of these agents that is still running is not stored unmarked.
		r.Service.NoteRevoked(ids...)
	}
	go func() {
		if r.Done != nil {
			defer r.Done()
		}
		ctx, cancel := context.WithTimeout(context.Background(), revokeTimeout)
		defer cancel()
		r.revoked(ctx, envID, ids)
	}()
}

// cleanAgents is agentIDs without an empty ID and without a repeat, in the order given.
func cleanAgents(agentIDs []string) []string {
	var out []string
	for _, id := range agentIDs {
		if id != "" && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// Run reconciles the results of revoked agents at once and then every r.Every until ctx ends. The revoke hook marks a
// revoked agent's results once, in the background: a failure (a busy writer) or a restart inside that window would
// otherwise leave them unmarked for good, so the agents table, which is where a revoke is committed, is read again
// here and the results it names are marked, audited and queued as the hook would have (D-03).
func (r *Revoker) Run(ctx context.Context) {
	every := r.Every
	if every <= 0 {
		every = DefaultReconcileEvery
	}
	clock := r.Clock
	if clock == nil {
		clock = stackops.RealClock()
	}
	for {
		n := r.Reconcile(ctx)
		if r.Reconciled != nil {
			r.Reconciled(n)
		}
		select {
		case <-ctx.Done():
			return
		case <-clock.After(every):
		}
	}
}

// Reconcile marks the results of agents the agents table says are revoked and that are not marked yet, audits one
// row for each such agent and queues each marked key for a full scan, as OnRevoked does. It returns how many
// results it marked. A result that is marked already is left alone, so a run after OnRevoked finds nothing to do.
func (r *Revoker) Reconcile(ctx context.Context) int {
	marks, err := r.Store.MarkRevokedAgentResults(ctx)
	if err != nil {
		if ctx.Err() == nil {
			r.log().Error("the results of revoked agents could not be reconciled", "error", err)
		}
		return 0
	}
	var agents []string
	byAgent := map[string][]ResultRef{}
	envOf := map[string]string{}
	for _, m := range marks {
		if _, seen := byAgent[m.AgentID]; !seen {
			agents = append(agents, m.AgentID)
			envOf[m.AgentID] = m.EnvID
		}
		byAgent[m.AgentID] = append(byAgent[m.AgentID], m.Ref)
	}
	var reqs [][]Request
	for _, id := range agents {
		reqs = append(reqs, r.requests(byAgent[id]))
	}
	for i, id := range agents {
		r.record(ctx, envOf[id], id, len(byAgent[id]), len(reqs[i]))
	}
	if r.Service != nil {
		for _, per := range reqs {
			for _, req := range per {
				r.Service.Submit(req)
			}
		}
	}
	return len(marks)
}

// requests are the forced full scans that replace the marked results, one for each environment that may read each.
func (r *Revoker) requests(refs []ResultRef) []Request {
	var out []Request
	for _, ref := range refs {
		for _, env := range r.readers(ref) {
			k := ref.Key
			out = append(out, Request{
				Target: Target{Key: &k}, Scope: ref.Scope, EnvID: env, Priority: PriorityOnDemand, Mode: ModeScan,
				Force:  true,
				Waiter: Waiter{EnvID: env},
			})
		}
	}
	return out
}

func (r *Revoker) revoked(ctx context.Context, envID string, ids []string) {
	byAgent, err := r.Store.MarkSourceRevokedByAgent(ctx, ids)
	if err != nil {
		// Run's next reconcile marks them: the agents table already says the agent is revoked.
		r.log().Error("the results of a revoked agent could not be marked; the next reconcile will", "env", envID, "agents", ids, "error", err)
		return
	}
	// Every request is worked out before the first row is written, so a row says how many scans follow it.
	reqs := make([][]Request, len(ids))
	for i, refs := range byAgent {
		reqs[i] = r.requests(refs)
	}
	for i, id := range ids {
		r.record(ctx, envID, id, len(byAgent[i]), len(reqs[i]))
	}
	if r.Service == nil {
		return
	}
	for _, per := range reqs {
		for _, req := range per {
			r.Service.Submit(req)
		}
	}
}

// readers are the environments a scan of the result's key may be queued for (D-03, T-32-32): for a shared result
// those that scan and share their results, for an environment's own result that environment if it scans.
func (r *Revoker) readers(ref ResultRef) []string {
	if r.Policy == nil {
		return nil
	}
	if ref.Scope != ScopeShared {
		env := string(ref.Scope)
		if r.Policy.Effective(env).Enabled {
			return []string{env}
		}
		return nil
	}
	var out []string
	for _, env := range r.Policy.EnabledEnvs() {
		if r.Policy.Effective(env).ShareResults {
			out = append(out, env)
		}
	}
	return out
}

// record writes the audit row of one revoked agent.
func (r *Revoker) record(ctx context.Context, envID, agentID string, results, requeued int) {
	if r.Audit == nil {
		return
	}
	err := r.Audit.Record(ctx, audit.Entry{
		Actor:      audit.SystemVulnScan,
		Action:     audit.ActionVulnResultSourceRevoked,
		TargetType: "agent",
		TargetID:   agentID,
		EnvID:      envID,
		Result:     audit.ResultSuccess,
		Details: map[string]string{
			"agent":    agentID,
			"results":  strconv.Itoa(results),
			"requeued": strconv.Itoa(requeued),
		},
	})
	if err != nil {
		r.log().Error("the revoke of an agent's results could not be audited", "env", envID, "agent", agentID, "error", err)
	}
}
