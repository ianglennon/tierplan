// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package envs

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

// Removing an environment retires every agent it still has, and each retire is a security-tagged
// agent.revoked entry, so the audit log's Security view lists it (HARD-03, D-06).

func insertTestAgent(t *testing.T, r *rig, envID, id, name string) {
	t.Helper()
	if err := r.st.Q.InsertAgent(context.Background(), sqlc.InsertAgentParams{
		ID: id, EnvID: envID, Name: name, Role: "standalone", EngineID: "ENG:" + id,
		PublicKey: []byte("key-" + id), CertSerial: "serial-" + id, CertFingerprint: "fp-" + id,
		CertNotAfter: r.clk.now().Add(1000).UnixNano(), AgentVersion: "test", CreatedAt: r.clk.now().UnixNano(),
	}); err != nil {
		t.Fatal(err)
	}
}

func TestEnvironmentRemovalRetireIsSecurityTagged(t *testing.T) {
	r := newRig(t, dockertest.FakeConfig{})
	insertAgentEnv(t, r, "agent-env-1", "Remote")
	insertTestAgent(t, r, "agent-env-1", "ag-1", "host-1")
	insertTestAgent(t, r, "agent-env-1", "ag-2", "host-2")
	insertTestAgent(t, r, "agent-env-1", "ag-old", "host-old")
	if n, err := r.st.Q.RevokeAgent(context.Background(), sqlc.RevokeAgentParams{
		RevokedAt: sql.NullInt64{Int64: 1, Valid: true}, RevokedBy: sql.NullString{String: "u1", Valid: true},
		RevokeReason: sql.NullString{String: "gone", Valid: true}, ID: "ag-old", EnvID: "agent-env-1",
	}); err != nil || n != 1 {
		t.Fatalf("revoking the old agent: %d rows, %v", n, err)
	}

	if err := r.svc.Remove(context.Background(), admin, "agent-env-1", "203.0.113.5", "test", false); err != nil {
		t.Fatal(err)
	}

	rows := r.audits(t, audit.ActionAgentRevoked)
	if len(rows) != 2 {
		t.Fatalf("%d agent.revoked entries, want 2 (the revoked agent has none): %+v", len(rows), rows)
	}
	targets := map[string]bool{}
	for _, a := range rows {
		targets[a.TargetID] = true
		d := map[string]string{}
		if err := json.Unmarshal([]byte(a.Details), &d); err != nil {
			t.Fatalf("details %q: %v", a.Details, err)
		}
		if d[audit.DetailTag] != audit.TagSecurity || d["reason"] != removedReason || d["fingerprint"] == "" || d["node"] == "" {
			t.Errorf("details of %s = %v, want tag=security reason=%s with the node and fingerprint as before", a.TargetID, d, removedReason)
		}
	}
	if !targets["ag-1"] || !targets["ag-2"] || targets["ag-old"] {
		t.Errorf("targets = %v, want ag-1 and ag-2 only", targets)
	}
}
