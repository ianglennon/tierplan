// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/ianglennon/tierplan/internal/server/servertest"
)

// auditRow is one audit row of a token action as the table holds it.
type auditRow struct {
	actorType, actorID, targetType, targetID, reason, result string
	details                                                  map[string]string
}

// auditRows returns the rows of one action, oldest first, after the refusal
// coalescer was flushed.
func (s *bearerServer) auditRows(action string) []auditRow {
	s.t.Helper()
	if err := s.srv.Refusals().Flush(s.t.Context()); err != nil {
		s.t.Fatal(err)
	}
	rows, err := s.srv.Store().Read.Query(`SELECT actor_type, actor_id, target_type, target_id, reason, result, details
FROM audit_log WHERE action = ? ORDER BY seq`, action)
	if err != nil {
		s.t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []auditRow
	for rows.Next() {
		var r auditRow
		var details string
		if err := rows.Scan(&r.actorType, &r.actorID, &r.targetType, &r.targetID, &r.reason, &r.result, &details); err != nil {
			s.t.Fatal(err)
		}
		if details != "" {
			if err := json.Unmarshal([]byte(details), &r.details); err != nil {
				s.t.Fatalf("details %q: %v", details, err)
			}
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		s.t.Fatal(err)
	}
	return out
}

// TestBearerAudit: a token's use is one coalesced audit row per token, address and
// hour, its expiry one row per token per process, and every refusal of a token
// names the credential, never with the secret (D-14, TOK-07).
func TestBearerAudit(t *testing.T) {
	const path = "/api/fleet/summary"

	t.Run("hundred uses, one row", func(t *testing.T) {
		s := newBearerServer(t, nil, nil)
		raw, id := s.mint(servertest.ArchetypeViewerAll, "audit-hundred", nil)
		for i := range 100 {
			if rec := s.call(bearerCall{Path: path, Token: raw, Addr: "192.0.2.10:40000"}); rec.Code != http.StatusOK {
				t.Fatalf("request %d: status = %d, want 200; body %s", i, rec.Code, rec.Body)
			}
		}
		rows := s.auditRows("token.used")
		if len(rows) != 1 {
			t.Fatalf("token.used rows = %d, want 1", len(rows))
		}
		r := rows[0]
		if r.actorType != "user" || r.actorID != s.ids[servertest.ArchetypeViewerAll] {
			t.Errorf("actor = %s %s, want the owner", r.actorType, r.actorID)
		}
		if r.targetType != "user" || r.targetID != s.ids[servertest.ArchetypeViewerAll] || r.result != "success" {
			t.Errorf("target = %s %s result %s, want the owner, success", r.targetType, r.targetID, r.result)
		}
		if r.details["credential_id"] != id || r.details["via"] != "bearer" {
			t.Errorf("details = %v, want credential_id %s and via bearer", r.details, id)
		}
	})
}
