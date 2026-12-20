// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"net/http"
	"testing"

	"github.com/ianglennon/tierplan/internal/store/storetest"
)

// The environment Access tab and the grant candidates mark a service account
// (Phase 42, D-05, D-08, D-15, UI-SPEC H). The flag is read from users.kind in
// the same query as the row, so the tests name a service account like a person
// and a person like a bot: a name proves nothing.

type serviceFlagResp struct {
	People []struct {
		Username string `json:"username"`
		Service  bool   `json:"service"`
	} `json:"people"`
	Teams []struct {
		Name    string `json:"name"`
		Members []struct {
			Username string `json:"username"`
			Service  bool   `json:"service"`
		} `json:"members"`
	} `json:"teams"`
}

func TestEnvAccessMarksServiceAccounts(t *testing.T) {
	t.Parallel()
	f := newEnvFix(t, richEngine())
	a, _ := f.twoEnvironments(t)
	f.addEnvUser(t, "carol", a.ID, "admin")
	f.addServiceAccount(t, "alice-ci", "nightly deploys")
	f.addEnvRole(t, "alice-ci", a.ID, "operator")
	f.addUser(t, "ci-bot", false)
	f.addEnvRole(t, "ci-bot", a.ID, "viewer")
	f.addTeam(t, "ops", "alice-ci", "ci-bot")
	f.addTeamRole(t, "team-ops", a.ID, "viewer")

	rec := f.envAccess(t, "carol", a.ID)
	if rec.code != http.StatusOK {
		t.Fatalf("GET access: %d %s, want 200", rec.code, rec.body)
	}
	var got serviceFlagResp
	decodeInto(t, rec, &got)

	service := map[string]bool{}
	for _, p := range got.People {
		service[p.Username] = p.Service
	}
	for name, want := range map[string]bool{"alice-ci": true, "ci-bot": false, "carol": false, "admin": false} {
		if got, ok := service[name]; !ok || got != want {
			t.Errorf("people: %s service = %v (listed %v), want %v; people = %+v", name, got, ok, want, service)
		}
	}

	if len(got.Teams) != 1 || got.Teams[0].Name != "ops" {
		t.Fatalf("teams = %+v, want the one team ops", got.Teams)
	}
	members := map[string]bool{}
	for _, m := range got.Teams[0].Members {
		members[m.Username] = m.Service
	}
	if len(members) != 2 || !members["alice-ci"] || members["ci-bot"] {
		t.Errorf("team members = %+v, want alice-ci true and ci-bot false", members)
	}
}

func TestEnvAccessInstanceAdminRowsAreHumansOnly(t *testing.T) {
	t.Parallel()
	f := newEnvFix(t, richEngine())
	a, _ := f.twoEnvironments(t)
	f.addEnvUser(t, "carol", a.ID, "admin")
	f.addServiceAccount(t, "robot", "")
	// A CHECK constraint keeps a service account from being an instance admin; force it past the check to prove the query
	// still lists humans only.
	storetest.ExecUnchecked(t, f.st, `UPDATE users SET instance_admin = 1 WHERE id = 'id-robot'`)

	rec := f.envAccess(t, "carol", a.ID)
	if rec.code != http.StatusOK {
		t.Fatalf("GET access: %d %s", rec.code, rec.body)
	}
	var got serviceFlagResp
	decodeInto(t, rec, &got)
	for _, p := range got.People {
		if p.Username == "robot" {
			t.Fatalf("a service account is listed as an instance admin: %+v", got.People)
		}
	}
}

func TestCandidatesOfferServiceAccounts(t *testing.T) {
	t.Parallel()
	f := newEnvFix(t, richEngine())
	a, _ := f.twoEnvironments(t)
	f.addEnvUser(t, "carol", a.ID, "admin")
	f.addServiceAccount(t, "alice-ci", "nightly deploys")
	f.addUser(t, "ci-bot", false)
	f.addServiceAccount(t, "off", "")
	f.addServiceAccount(t, "gone", "")
	f.addServiceAccount(t, "held", "")
	f.addEnvRole(t, "held", a.ID, "viewer")
	if _, err := f.st.Write.Exec(`UPDATE users SET disabled = 1 WHERE id = 'id-off'`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Write.Exec(`UPDATE users SET deleted_at = 1 WHERE id = 'id-gone'`); err != nil {
		t.Fatal(err)
	}

	rec := f.asUser(t, "carol", http.MethodGet, "/api/env/"+a.ID+"/access/candidates", "")
	if rec.code != http.StatusOK {
		t.Fatalf("GET candidates as an env Admin: %d %s, want 200", rec.code, rec.body)
	}
	var got struct {
		Users []struct {
			Username    string  `json:"username"`
			Service     bool    `json:"service"`
			Description *string `json:"description"`
		} `json:"users"`
	}
	decodeInto(t, rec, &got)
	seen := map[string]bool{}
	for _, u := range got.Users {
		seen[u.Username] = true
		switch u.Username {
		case "alice-ci":
			if !u.Service || u.Description == nil || *u.Description != "nightly deploys" {
				t.Errorf("alice-ci = %+v, want service with its description", u)
			}
		case "ci-bot":
			if u.Service || u.Description != nil {
				t.Errorf("ci-bot = %+v, want a human with no description", u)
			}
		}
	}
	for _, name := range []string{"alice-ci", "ci-bot"} {
		if !seen[name] {
			t.Errorf("%s is not offered: %+v", name, got.Users)
		}
	}
	for _, name := range []string{"off", "gone", "held"} {
		if seen[name] {
			t.Errorf("%s is offered, want it left out: %+v", name, got.Users)
		}
	}
}
