// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/vulnscan"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The mute routes of the findings bell (Phase 33, D-16b, D-17, D-18): the store is the real one over the fixture's database.

const nginxRepo = "docker.io/library/nginx"

// muteFix is the ignore fixture with the alert store wired into the mute routes.
type muteFix struct {
	*ignoreFix
	alertStore *vulnscan.AlertStore
}

func newMuteFix(t *testing.T) *muteFix {
	t.Helper()
	f := &muteFix{ignoreFix: newIgnoreFix(t)}
	f.alertStore = &vulnscan.AlertStore{Q: f.st.Q, W: f.st.Write}
	f.vulnscan.Alerts = f.alertStore
	f.h = f.build(t)
	return f
}

func (f *muteFix) mutesPath(env string) string { return "/api/env/" + env + "/vulns/alerts/mutes" }

// muteResp is one muted repository in an answer.
type muteResp struct {
	Repository string `json:"repository"`
	MutedBy    string `json:"mutedBy"`
	MutedAt    string `json:"mutedAt"`
}

func (f *muteFix) mutes(t *testing.T, who string) []muteResp {
	t.Helper()
	var got struct {
		Mutes []muteResp `json:"mutes"`
	}
	if code := f.send(t, who, http.MethodGet, f.mutesPath(f.envID), "", &got); code != http.StatusOK {
		t.Fatalf("GET mutes = %d, want 200", code)
	}
	return got.Mutes
}

type muteResult struct {
	Repository string `json:"repository"`
	Muted      bool   `json:"muted"`
	Changed    bool   `json:"changed"`
}

func (f *muteFix) set(t *testing.T, who, method, segment string) (int, muteResult) {
	t.Helper()
	var got muteResult
	code := f.send(t, who, method, f.mutesPath(f.envID)+"/"+segment, "", &got)
	return code, got
}

func TestVulnAlertMuteRoundTrip(t *testing.T) {
	t.Parallel()
	f := newMuteFix(t)
	code, res := f.set(t, "envadmin", http.MethodPut, "nginx")
	if code != http.StatusOK || res != (muteResult{Repository: nginxRepo, Muted: true, Changed: true}) {
		t.Fatalf("PUT = %d %+v, want 200 muted and changed", code, res)
	}
	got := f.mutes(t, "viewer")
	if len(got) != 1 || got[0].Repository != nginxRepo || got[0].MutedBy == "" || got[0].MutedAt == "" {
		t.Fatalf("mutes = %+v, want docker.io/library/nginx with mutedBy and mutedAt", got)
	}
	rows := f.scanAudits(t, audit.ActionVulnAlertsMuted)
	if len(rows) != 1 || rows[0].Details["repository"] != nginxRepo || rows[0].EnvID != f.envID || rows[0].Result != string(audit.ResultSuccess) {
		t.Fatalf("audit rows = %+v, want one for the repository", rows)
	}

	code, res = f.set(t, "envadmin", http.MethodPut, "nginx")
	if code != http.StatusOK || res.Changed || !res.Muted {
		t.Fatalf("second PUT = %d %+v, want 200 with changed false", code, res)
	}
	if n := len(f.scanAudits(t, audit.ActionVulnAlertsMuted)); n != 1 {
		t.Errorf("%d mute rows after a no-op, want 1", n)
	}

	code, res = f.set(t, "envadmin", http.MethodDelete, "docker.io%2Flibrary%2Fnginx")
	if code != http.StatusOK || res != (muteResult{Repository: nginxRepo, Muted: false, Changed: true}) {
		t.Fatalf("DELETE = %d %+v, want 200 unmuted and changed", code, res)
	}
	if got := f.mutes(t, "viewer"); len(got) != 0 {
		t.Errorf("mutes = %+v, want none", got)
	}
	if rows := f.scanAudits(t, audit.ActionVulnAlertsUnmuted); len(rows) != 1 || rows[0].Details["repository"] != nginxRepo {
		t.Fatalf("unmute audit rows = %+v, want one", rows)
	}
	code, res = f.set(t, "envadmin", http.MethodDelete, "nginx")
	if code != http.StatusOK || res.Changed {
		t.Fatalf("second DELETE = %d %+v, want 200 with changed false", code, res)
	}
	if n := len(f.scanAudits(t, audit.ActionVulnAlertsUnmuted)); n != 1 {
		t.Errorf("%d unmute rows after a no-op, want 1", n)
	}
}

func TestVulnAlertMutePermissions(t *testing.T) {
	t.Parallel()
	f := newMuteFix(t)
	for _, who := range []string{"viewer", "operator"} {
		for _, method := range []string{http.MethodPut, http.MethodDelete} {
			if code, _ := f.set(t, who, method, "nginx"); code != http.StatusForbidden {
				t.Errorf("%s %s = %d, want 403", who, method, code)
			}
		}
	}
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		if code, typ := f.problem(t, "stranger", method, f.mutesPath(f.envID)+"/nginx", ""); code != http.StatusNotFound || typ != "environment_not_found" {
			t.Errorf("stranger %s = %d %q, want 404 environment_not_found", method, code, typ)
		}
	}
	if code, _ := f.problem(t, "stranger", http.MethodGet, f.mutesPath(f.envID), ""); code != http.StatusNotFound {
		t.Errorf("stranger GET = %d, want 404", code)
	}
	// An Env Admin of another environment only has no say here.
	if code, _ := f.set(t, "env2admin", http.MethodPut, "nginx"); code != http.StatusNotFound && code != http.StatusForbidden {
		t.Errorf("env2admin PUT = %d, want 404 or 403", code)
	}
	if got := f.mutes(t, "envadmin"); len(got) != 0 {
		t.Errorf("mutes = %+v, want none written", got)
	}
	for _, action := range []string{audit.ActionVulnAlertsMuted, audit.ActionVulnAlertsUnmuted} {
		if n := len(f.scanAudits(t, action)); n != 0 {
			t.Errorf("%d %s rows, want none", n, action)
		}
	}
}

func TestVulnAlertMuteRepository(t *testing.T) {
	t.Parallel()
	f := newMuteFix(t)
	if code, typ := f.problem(t, "envadmin", http.MethodPut, f.mutesPath(f.envID)+"/Nginx", ""); code != http.StatusUnprocessableEntity || typ != "invalid_repository" {
		t.Errorf("PUT Nginx = %d %q, want 422 invalid_repository", code, typ)
	}
	for _, bad := range []string{"a%20b", "%2F", "nginx%00"} {
		if code, typ := f.problem(t, "envadmin", http.MethodPut, f.mutesPath(f.envID)+"/"+bad, ""); code != http.StatusUnprocessableEntity || typ != "invalid_repository" {
			t.Errorf("PUT %s = %d %q, want 422 invalid_repository", bad, code, typ)
		}
	}
	if got := f.mutes(t, "viewer"); len(got) != 0 {
		t.Fatalf("mutes = %+v after refused segments, want none", got)
	}

	code, res := f.set(t, "envadmin", http.MethodPut, "-")
	if code != http.StatusOK || res != (muteResult{Repository: "", Muted: true, Changed: true}) {
		t.Fatalf("PUT - = %d %+v, want the unnamed images muted", code, res)
	}
	if got := f.mutes(t, "viewer"); len(got) != 1 || got[0].Repository != "" {
		t.Fatalf("mutes = %+v, want the one with repository \"\"", got)
	}

	if code, res := f.set(t, "envadmin", http.MethodPut, "ghcr.io%2Facme%2Fapp"); code != http.StatusOK || !res.Changed || res.Repository != "ghcr.io/acme/app" {
		t.Fatalf("PUT escaped = %d %+v, want ghcr.io/acme/app muted", code, res)
	}
	// The same repository with a lower-case escape and a tag is the same mute.
	if code, res := f.set(t, "envadmin", http.MethodPut, "ghcr.io%2facme%2fapp%3Alatest"); code != http.StatusOK || res.Changed || res.Repository != "ghcr.io/acme/app" {
		t.Fatalf("PUT again = %d %+v, want the same mute, unchanged", code, res)
	}
	if code, res := f.set(t, "envadmin", http.MethodDelete, "-"); code != http.StatusOK || !res.Changed {
		t.Fatalf("DELETE - = %d %+v, want the unnamed mute lifted", code, res)
	}
}

func TestVulnAlertMuteLeavesTheBellAtOnce(t *testing.T) {
	t.Parallel()
	f := newMuteFix(t)
	f.envWarningsVulnFindings = &api.VulnFindingsBellDeps{
		ScanOn: func(string) bool { return true },
		Facts:  f.alertStore.BellFacts,
	}
	f.h = f.build(t)
	crossed := f.envWarningsNow().Add(-time.Hour)
	steps := testsupport.Steps(t)
	err := f.alertStore.Apply(steps(), f.envID, vulnscan.LedgerPlan{Insert: []vulnscan.LedgerRow{{
		Identity:       vulnscan.Identity{Repository: nginxRepo, VulnID: "CVE-2026-0001", Pkg: "openssl"},
		FirstCrossedAt: crossed, LastCrossedAt: crossed, Active: true, Tenths: 98,
	}}})
	if err != nil {
		t.Fatal(err)
	}

	count := func() int {
		c := f.cookies["viewer"]
		rec := f.call(t, authReq{method: http.MethodGet, path: "/api/environments/warnings", cookie: c[0], csrf: c[1]})
		if rec.Code != http.StatusOK {
			t.Fatalf("GET warnings = %d: %s", rec.Code, rec.Body)
		}
		var body struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, it := range body.Items {
			if it.ID == "vuln_findings_new" {
				n++
			}
		}
		return n
	}
	if n := count(); n != 1 {
		t.Fatalf("before the mute the bell has %d findings items, want 1", n)
	}
	if code, _ := f.set(t, "envadmin", http.MethodPut, "nginx"); code != http.StatusOK {
		t.Fatalf("PUT = %d", code)
	}
	if n := count(); n != 0 {
		t.Errorf("after the mute the bell has %d findings items, want 0", n)
	}
	if code, _ := f.set(t, "envadmin", http.MethodDelete, "nginx"); code != http.StatusOK {
		t.Fatalf("DELETE = %d", code)
	}
	if n := count(); n != 1 {
		t.Errorf("after the unmute the bell has %d findings items, want 1", n)
	}
}
