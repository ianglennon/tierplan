// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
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

type serviceImpactResp struct {
	Impact []struct {
		Username   string `json:"username"`
		Service    bool   `json:"service"`
		LiveTokens int    `json:"liveTokens"`
		Before     string `json:"before"`
		After      string `json:"after"`
	} `json:"impact"`
}

func TestTeamManagerAddsAServiceAccount(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	cookie, csrf := f.signIn(t, "admin", false)
	f.addUser(t, "alice", false)
	botID := f.addServiceAccount(t, "ci-bot", "nightly deploys")
	team := f.createTeamAPI(t, cookie, csrf, "ops")
	f.addTeamRole(t, team.ID, "env-a", "operator")
	// Two live tokens and one revoked: the preview counts the live ones.
	for i, revoked := range []any{nil, nil, 1} {
		if _, err := f.st.Write.Exec(`INSERT INTO api_tokens (id, owner_id, name, hash, hint, mode, env_scope, created_at, created_by, revoked_at)
			VALUES (?, ?, ?, ?, 'abcd', 'read', 'all', 1, ?, ?)`, "tok-"+string(rune('a'+i)), botID, "t"+string(rune('a'+i)), []byte{byte(i + 1)}, botID, revoked); err != nil {
			t.Fatal(err)
		}
	}

	// Added through the member route exactly as a user is, with the same audit action.
	rec := f.addMembersAPI(t, cookie, csrf, team.ID, botID)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"added":1`) {
		t.Fatalf("add service account: %d %s", rec.Code, rec.Body)
	}
	if n := len(f.audits(t, "team.member_added")); n != 1 {
		t.Fatalf("team.member_added entries = %d, want 1", n)
	}
	if m := f.readServiceTeam(t, cookie, team.ID)["ci-bot"]; !m.Service || m.Status != "active" {
		t.Fatalf("member = %+v, want a service account that is active", m)
	}

	// The preview of its removal lists it as one, with its live tokens, and changes nothing.
	rec = f.preview(t, cookie, csrf, team.ID, "remove_member", botID)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body)
	}
	var got serviceImpactResp
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Impact) != 1 || got.Impact[0].Username != "ci-bot" || !got.Impact[0].Service || got.Impact[0].LiveTokens != 2 ||
		got.Impact[0].Before != "operator" || got.Impact[0].After != "none" {
		t.Fatalf("preview = %+v, want ci-bot, service, 2 live tokens, operator to none", got)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM team_members WHERE team_id = ?`, team.ID); n != 1 {
		t.Fatalf("members after the preview = %d, want 1", n)
	}
	if n := len(f.audits(t, "team.member_removed")); n != 0 {
		t.Fatalf("the preview wrote %d audit entries", n)
	}

	// Removed through the member route, as a user is.
	rec = f.teamCall(t, cookie, csrf, http.MethodDelete, "/api/teams/"+team.ID+"/members/"+botID, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("remove service account: %d %s", rec.Code, rec.Body)
	}
	if n := len(f.audits(t, "team.member_removed")); n != 1 {
		t.Fatalf("team.member_removed entries = %d, want 1", n)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM team_members WHERE team_id = ?`, team.ID); n != 0 {
		t.Fatalf("members after the removal = %d, want 0", n)
	}
}
