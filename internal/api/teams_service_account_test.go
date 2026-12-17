// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/ianglennon/tierplan/internal/config"
)

// Team member lists and impact previews mark a service account (Phase 42, D-05,
// D-15, D-17, AM-06). The flag and status come from users.kind in the same
// query as the row, so the tests name a service account like a person.

type serviceMemberResp struct {
	UserID      string `json:"userId"`
	Username    string `json:"username"`
	Description string `json:"description"`
	Service     bool   `json:"service"`
	Status      string `json:"status"`
}

type serviceTeamResp struct {
	Members []serviceMemberResp `json:"members"`
}

func (f *authFixture) readServiceTeam(t *testing.T, cookie, teamID string) map[string]serviceMemberResp {
	t.Helper()
	rec := f.teamCall(t, cookie, "", http.MethodGet, "/api/teams/"+teamID, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("get team: %d %s", rec.Code, rec.Body)
	}
	var d serviceTeamResp
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	out := map[string]serviceMemberResp{}
	for _, m := range d.Members {
		out[m.Username] = m
	}
	return out
}

func TestTeamMembersMarkServiceAccounts(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	cookie, _ := f.signIn(t, "admin", false)
	f.addUser(t, "alice", false)
	f.addServiceAccount(t, "alice-ci", "nightly deploys")
	team := f.addTeam(t, "ops", "alice", "alice-ci")

	got := f.readServiceTeam(t, cookie, team)
	if m := got["alice-ci"]; !m.Service || m.Description != "nightly deploys" || m.Status != "active" {
		t.Fatalf("service member = %+v, want service, its description, active (never an invite state)", m)
	}
	if m := got["alice"]; m.Service || m.Description != "" || m.Status != "active" {
		t.Fatalf("human member = %+v, want service false, no description, active", m)
	}

	if _, err := f.st.Write.Exec(`UPDATE users SET disabled = 1 WHERE id = 'id-alice-ci'`); err != nil {
		t.Fatal(err)
	}
	got = f.readServiceTeam(t, cookie, team)
	if m := got["alice-ci"]; !m.Service || m.Status != "disabled" {
		t.Fatalf("disabled service member = %+v, want service, disabled", m)
	}
}
