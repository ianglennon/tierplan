// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package agents_test

import (
	"encoding/json"
	"testing"

	"github.com/ianglennon/tierplan/internal/audit"
)

// The paths that retire an agent row each write a security-tagged audit entry, so the audit
// log's Security view lists them (HARD-03, D-06). This file enumerates them: the admin Revoke
// is here, and plan 36-05 adds the rest.

// detailsOf decodes the details of the audit entries of one action, oldest first.
func detailsOf(t *testing.T, r *rig, action string) []map[string]string {
	t.Helper()
	var out []map[string]string
	for _, raw := range auditRows(t, r.st, action) {
		d := map[string]string{}
		if err := json.Unmarshal([]byte(raw), &d); err != nil {
			t.Fatalf("details %q: %v", raw, err)
		}
		out = append(out, d)
	}
	return out
}

func TestRevokeAuditIsSecurityTagged(t *testing.T) {
	r := newRig(t)
	c := r.create(t, "Swarm")
	res, err := r.enrolWith(t, c.JoinToken, swarmWorker)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.svc.Revoke(r.ctx, ops, c.EnvID, res.AgentID, "decommissioned", "203.0.113.5", "test"); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	got := detailsOf(t, r, "agent.revoked")
	if len(got) != 1 {
		t.Fatalf("%d agent.revoked entries, want 1", len(got))
	}
	d := got[0]
	if d[audit.DetailTag] != audit.TagSecurity || d["node"] != "worker-1" || d["fingerprint"] == "" || d["reason"] != "decommissioned" {
		t.Errorf("details = %v, want tag=security with the node, fingerprint and reason as before", d)
	}
}

func TestRevokeAndBlockTagsOnlyTheRevoke(t *testing.T) {
	r := newRig(t)
	c := r.create(t, "Swarm")
	res, err := r.enrolWith(t, c.JoinToken, swarmWorker)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.svc.Revoke(r.ctx, ops, c.EnvID, res.AgentID, "", "", ""); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if got := detailsOf(t, r, "agent.revoked"); len(got) != 1 || got[0][audit.DetailTag] != audit.TagSecurity {
		t.Errorf("agent.revoked = %v, want one entry tagged security", got)
	}
	blocked := detailsOf(t, r, "agent.blocked")
	if len(blocked) != 2 {
		t.Fatalf("agent.blocked = %v, want one per identity", blocked)
	}
	for _, d := range blocked {
		if tag, ok := d[audit.DetailTag]; ok {
			t.Errorf("agent.blocked carries tag %q, want none: a block is not a retire", tag)
		}
	}
}
