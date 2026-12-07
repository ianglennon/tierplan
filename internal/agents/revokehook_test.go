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
