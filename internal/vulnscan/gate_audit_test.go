// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"testing"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/stackops"
)

// A request with no principal (a bulk update item) is audited by the identity it carries, never by the display name as an ID.
func TestGateAuditActorOfACallerWithoutPrincipal(t *testing.T) {
	f, _, sink := auditFix(t, 80, score("CVE-9-8", "libz", 9.8))
	req := overrideReq("")
	req.Override = nil
	req.Caller = stackops.Caller{Actor: "Olive", AuditActor: audit.Actor{Type: audit.ActorUser, ID: "u-olive", Name: "Olive"}}

	_, v := f.judgeReq(req)

	if v.Outcome != stackops.GateRefused {
		t.Fatalf("verdict = %+v, want refused", v)
	}
	rows := sink.rows()
	if len(rows) != 1 {
		t.Fatalf("%d audit rows, want one", len(rows))
	}
	if a := rows[0].Actor; a.ID != "u-olive" || a.Name != "Olive" || a.Type != audit.ActorUser {
		t.Errorf("actor = %+v, want u-olive (Olive)", a)
	}
}
