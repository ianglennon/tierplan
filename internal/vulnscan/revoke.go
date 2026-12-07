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
)

// revokeTimeout bounds the background work one revoke starts (T-32-34).
const revokeTimeout = 2 * time.Minute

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

func (r *Revoker) revoked(ctx context.Context, envID string, ids []string) {
	byAgent, err := r.Store.MarkSourceRevokedByAgent(ctx, ids)
	if err != nil {
		r.log().Error("the results of a revoked agent could not be marked", "env", envID, "agents", ids, "error", err)
		return
	}
	// Every request is worked out before the first row is written, so a row says how many scans follow it.
	reqs := make([][]Request, len(ids))
	for i, refs := range byAgent {
		for _, ref := range refs {
			for _, env := range r.readers(ref) {
				k := ref.Key
				reqs[i] = append(reqs[i], Request{
					Target: Target{Key: &k}, Scope: ref.Scope, EnvID: env, Priority: PriorityOnDemand, Mode: ModeScan,
					Force:  true,
					Waiter: Waiter{EnvID: env},
				})
			}
		}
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
