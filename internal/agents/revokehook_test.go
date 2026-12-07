// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package agents_test

import (
	"slices"
	"sync"
	"testing"
)

// hookCall is one call of the revoke hook.
type hookCall struct {
	env    string
	agents []string
	// statusAtCall is the status of the first agent's row when the hook ran, so a test can tell that the hook
	// followed the commit.
	statusAtCall string
}

// hookLog records the calls of a revoke hook.
type hookLog struct {
	mu    sync.Mutex
	r     *rig
	calls []hookCall
}

func (h *hookLog) hook(envID string, agentIDs []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := hookCall{env: envID, agents: agentIDs}
	if len(agentIDs) > 0 {
		_ = h.r.st.Read.QueryRow(`SELECT status FROM agents WHERE id = ?`, agentIDs[0]).Scan(&c.statusAtCall)
	}
	h.calls = append(h.calls, c)
}

func (h *hookLog) list() []hookCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.calls)
}

// hooked registers a revoke hook on the rig's service and returns what it records.
func hooked(r *rig) *hookLog {
	h := &hookLog{r: r}
	r.svc.WithRevokeHook(h.hook)
	return h
}

func TestRevokeHookCalled(t *testing.T) {
	r := newRig(t)
	h := hooked(r)
	c := r.create(t, "Swarm")
	res, err := r.enrolWith(t, c.JoinToken, swarmWorker)
	if err != nil {
		t.Fatal(err)
	}
	if got := h.list(); len(got) != 0 {
		t.Fatalf("the hook was called by an enrolment that replaced nothing: %+v", got)
	}

	if err := r.svc.Revoke(r.ctx, ops, c.EnvID, res.AgentID, "decommissioned", "", ""); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	got := h.list()
	if len(got) != 1 || got[0].env != c.EnvID || !slices.Equal(got[0].agents, []string{res.AgentID}) {
		t.Fatalf("hook calls = %+v, want one with (%s, [%s])", got, c.EnvID, res.AgentID)
	}
	if got[0].statusAtCall != "revoked" {
		t.Errorf("the hook ran while the agent's row said %q: it must follow the commit", got[0].statusAtCall)
	}

	// A refused revoke is no revoke: the hook is not called again.
	if err := r.svc.Revoke(r.ctx, ops, c.EnvID, res.AgentID, "", "", ""); err == nil {
		t.Fatal("a second Revoke succeeded")
	}
	if got := h.list(); len(got) != 1 {
		t.Errorf("a refused revoke called the hook: %+v", got)
	}
}

// wantOneCall fails unless the hook was called exactly once, with envID and agentIDs in that order, after the
// commit.
func wantOneCall(t *testing.T, h *hookLog, envID string, agentIDs ...string) {
	t.Helper()
	got := h.list()
	if len(got) != 1 || got[0].env != envID || !slices.Equal(got[0].agents, agentIDs) {
		t.Fatalf("hook calls = %+v, want one with (%s, %v)", got, envID, agentIDs)
	}
	if got[0].statusAtCall != "revoked" {
		t.Errorf("the hook ran while the first agent's row said %q: it must follow the commit", got[0].statusAtCall)
	}
}

// Every path that revokes an agent funnels into afterRevoke, so each of them tells the scan service (D-03).
func TestRevokeHookEveryPath(t *testing.T) {
	t.Run("Revoke", func(t *testing.T) {
		r := newRig(t)
		s := newSwarmEnv(t, r, "prod")
		h := hooked(r)
		if err := r.svc.Revoke(r.ctx, admin, s.c.EnvID, s.w2.id, "gone", "", ""); err != nil {
			t.Fatal(err)
		}
		wantOneCall(t, h, s.c.EnvID, s.w2.id)
	})
	t.Run("AutoRevoke", func(t *testing.T) {
		r := newRig(t)
		s := newSwarmEnv(t, r, "prod")
		h := hooked(r)
		if err := r.svc.AutoRevoke(r.ctx, s.c.EnvID, s.w2.id); err != nil {
			t.Fatal(err)
		}
		wantOneCall(t, h, s.c.EnvID, s.w2.id)
	})
	t.Run("RevokeRemovedNode", func(t *testing.T) {
		r := newRig(t)
		s := newSwarmEnv(t, r, "prod")
		h := hooked(r)
		if err := r.svc.RevokeRemovedNode(r.ctx, admin, s.c.EnvID, s.w2.id, "", ""); err != nil {
			t.Fatal(err)
		}
		wantOneCall(t, h, s.c.EnvID, s.w2.id)
	})
	t.Run("an enrolment that replaces an agent", func(t *testing.T) {
		r := newRig(t)
		s := newSwarmEnv(t, r, "prod")
		h := hooked(r)
		again := r.enrolFacts(t, s.c, worker("ENG:W2-prod", "node-w2-prod", "wrk-2"))
		if again.id == s.w2.id {
			t.Fatal("the second enrolment got the first agent's ID")
		}
		wantOneCall(t, h, s.c.EnvID, s.w2.id)
	})
	t.Run("the duplicates retired for a node list", func(t *testing.T) {
		r, s, again := unverifiedDuplicate(t)
		r.svc.WithLive(liveSet{again.id: true})
		h := hooked(r)
		s.reaper.Observe(r.ctx, s.c.EnvID, s.list("prod", "w1", "w2"), s.managerRow.ID)
		wantOneCall(t, h, s.c.EnvID, s.w2.id)
		// A second list finds nothing to retire and tells nobody.
		s.reaper.Observe(r.ctx, s.c.EnvID, s.list("prod", "w1", "w2"), s.managerRow.ID)
		if got := h.list(); len(got) != 1 {
			t.Errorf("a list that retired nothing called the hook: %+v", got)
		}
	})
}

// One revoke of several agents is one call that keeps the order they were revoked in.
func TestRevokeHookOrder(t *testing.T) {
	r := newRig(t)
	s := newSwarmEnv(t, r, "prod")
	r.svc.WithNodeLists(&fakeNodeLists{})
	// Two nodes enrol again with no node list held, so each has two active rows.
	again1 := r.enrolFacts(t, s.c, worker("ENG:W1-prod", "node-w1-prod", "wrk-1"))
	again2 := r.enrolFacts(t, s.c, worker("ENG:W2-prod", "node-w2-prod", "wrk-2"))
	r.svc.WithLive(liveSet{again1.id: true, again2.id: true})
	h := hooked(r)

	s.reaper.Observe(r.ctx, s.c.EnvID, s.list("prod", "w1", "w2"), s.managerRow.ID)

	got := h.list()
	if len(got) != 1 || len(got[0].agents) != 2 {
		t.Fatalf("hook calls = %+v, want one call naming both retired agents", got)
	}
	rows, err := r.st.Read.Query(`SELECT target_id FROM audit_log WHERE action = 'agent.revoked' ORDER BY ts, id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var revoked []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		revoked = append(revoked, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got[0].agents, revoked) {
		t.Errorf("the hook got %v, the audit rows were written for %v: the order must be the one they were revoked in", got[0].agents, revoked)
	}
	if !slices.Contains(got[0].agents, s.w1.id) || !slices.Contains(got[0].agents, s.w2.id) {
		t.Errorf("the hook got %v, want the earlier agents of both nodes %s and %s", got[0].agents, s.w1.id, s.w2.id)
	}
}

// The slice the hook gets is its own: keeping it, or changing it, touches nothing in the service.
func TestRevokeHookGetsACopy(t *testing.T) {
	r := newRig(t)
	s := newSwarmEnv(t, r, "prod")
	var kept []string
	r.svc.WithRevokeHook(func(_ string, ids []string) {
		kept = ids
		ids[0] = "tampered"
	})
	if err := r.svc.AutoRevoke(r.ctx, s.c.EnvID, s.w2.id); err != nil {
		t.Fatal(err)
	}
	if len(kept) != 1 {
		t.Fatalf("hook got %v", kept)
	}
	if a := r.agentRow(t, s.w2.id); a.status != "revoked" {
		t.Errorf("the agent is %+v", a)
	}
}
