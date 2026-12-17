// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package access_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/access"
)

// An impact preview never understates who loses access: a service account is
// listed like a person, marked as one, with the tokens it holds live (Phase 42,
// D-17, research Pitfall 8.5).

// serviceImpactFixture is a team that is the only source of "ci-bot" (a
// service account with three tokens: two live, one revoked, and a fourth that
// has expired) and of "alice" (a person).
func serviceImpactFixture(t *testing.T) (*ownedFixture, access.Team) {
	t.Helper()
	f := newOwnedFixture(t)
	f.addServiceAccount(t, "ci-bot")
	f.addUser(t, "alice")
	team := f.createTeam(t, "ops")
	f.assignTeam(t, team.ID, "operator", "env-a")
	f.join(t, team.ID, "ci-bot", "alice")
	now := f.clk.now().UnixNano()
	insertToken(t, f.fixture, "tok-live-1", "ci-bot", 0, 0)
	insertToken(t, f.fixture, "tok-live-2", "ci-bot", now+3600*1e9, 0)
	insertToken(t, f.fixture, "tok-revoked", "ci-bot", 0, now-1)
	insertToken(t, f.fixture, "tok-expired", "ci-bot", now-1, 0)
	// A token of the person never counts as the service account's.
	insertToken(t, f.fixture, "tok-alice", "alice", 0, 0)
	return f, team
}

func TestImpactCountsServiceAccounts(t *testing.T) {
	f, team := serviceImpactFixture(t)
	before := f.snapshot(t)
	tokens := f.tokenRows(t)

	check := func(name string, rows []access.ImpactRow, err error, wantUsers ...string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var got []string
		for _, r := range rows {
			got = append(got, fmt.Sprintf("%s service=%v live=%d %s %s>%s", r.Username, r.Service, r.LiveTokens, r.EnvID, r.Before, r.After))
		}
		want := make([]string, 0, len(wantUsers))
		for _, u := range wantUsers {
			switch u {
			case "alice":
				want = append(want, "alice service=false live=0 env-a operator>none")
			case "ci-bot":
				want = append(want, "ci-bot service=true live=2 env-a operator>none")
			}
		}
		if strings.Join(got, "; ") != strings.Join(want, "; ") {
			t.Fatalf("%s: impact = %v\nwant %v", name, got, want)
		}
	}

	// Deleting the team lists the service account, sorted by username, beside the person.
	rows, err := f.svc.TeamImpact(f.ctx, team.ID, access.TeamOp{Kind: access.OpDeleteTeam})
	check("delete the team", rows, err, "alice", "ci-bot")

	// Removing the service account itself lists it the same way.
	rows, err = f.svc.TeamImpact(f.ctx, team.ID, access.TeamOp{Kind: access.OpRemoveMember, UserID: "ci-bot"})
	check("remove the service account", rows, err, "ci-bot")

	// Removing the person leaves the service account out and the person unmarked.
	rows, err = f.svc.TeamImpact(f.ctx, team.ID, access.TeamOp{Kind: access.OpRemoveMember, UserID: "alice"})
	check("remove the person", rows, err, "alice")

	if got := f.snapshot(t); got != before {
		t.Fatalf("the preview changed the database: %s, was %s", got, before)
	}
	if n := f.tokenRows(t); n != tokens {
		t.Fatalf("api_tokens rows = %d, was %d: a preview writes nothing", n, tokens)
	}
}

func TestImpactCountsLiveTokensOncePerAccountAcrossEnvironments(t *testing.T) {
	f, team := serviceImpactFixture(t)
	f.assignTeam(t, team.ID, "viewer", "env-b")

	rows, err := f.svc.TeamImpact(f.ctx, team.ID, access.TeamOp{Kind: access.OpRemoveMember, UserID: "ci-bot"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("impact = %+v, want a row for each of two environments", rows)
	}
	for _, r := range rows {
		if !r.Service || r.LiveTokens != 2 {
			t.Fatalf("row = %+v, want service with 2 live tokens on every environment row", r)
		}
	}
	if rows[0].EnvID != "env-a" || rows[1].EnvID != "env-b" || rows[0].Username != "ci-bot" {
		t.Fatalf("rows = %+v, want env-a then env-b", rows)
	}
}
