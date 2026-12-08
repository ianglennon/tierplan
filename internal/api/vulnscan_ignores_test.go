// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/ianglennon/tierplan/internal/vulnscan"
)

// The ignore routes (Phase 33, D-14, D-15, D-17, D-18): the store is the real one over the fixture's database, the
// alert hook records the environment IDs it is told, and the clock is the fixture's fixed one.

// ignoreFix is a scan fixture with a second environment, the users who hold each role on the first, one who is an
// Env Admin of the second only and one who is an Env Admin of every environment without being an instance admin.
type ignoreFix struct {
	*scanEnvFix
	env2 string
	// alerts is every environment ID AlertsChanged was called with, "" for an ignore of every environment.
	alerts []string
}

func newIgnoreFix(t *testing.T) *ignoreFix {
	t.Helper()
	a := newAgentFix(t)
	v := attachVulnScan(t, a.authFixture)
	env := a.srv.NewEnvironment(t, "Home swarm")
	env2 := a.srv.NewEnvironment(t, "Lab")
	for name, role := range map[string]string{"viewer": "viewer", "operator": "operator", "envadmin": "admin"} {
		v.addUser(t, name, false)
		v.addEnvRole(t, name, env.ID, role)
	}
	v.addUser(t, "env2admin", false)
	v.addEnvRole(t, "env2admin", env2.ID, "admin")
	v.addAllEnvAdmin(t, "alladmin")
	v.addUser(t, "stranger", false)
	f := &ignoreFix{scanEnvFix: &scanEnvFix{vulnScanFix: v, envID: env.ID, cookies: map[string][2]string{}}, env2: env2.ID}
	for _, name := range []string{"admin", "viewer", "operator", "envadmin", "env2admin", "alladmin", "stranger"} {
		cookie, csrf := v.signIn(t, name, false)
		f.cookies[name] = [2]string{cookie, csrf}
	}
	v.vulnscan.Ignores = &vulnscan.IgnoreStore{Q: v.st.Q, W: v.st.Write}
	v.vulnscan.AlertsChanged = func(envID string) { f.alerts = append(f.alerts, envID) }
	v.h = v.build(t)
	return f
}

// ignoreResp is one ignore in an answer.
type ignoreResp struct {
	ID         string  `json:"id"`
	VulnID     string  `json:"vulnId"`
	Pkg        string  `json:"pkg"`
	Repository string  `json:"repository"`
	EnvID      *string `json:"envId"`
	Scope      string  `json:"scope"`
	Category   string  `json:"category"`
	Reason     string  `json:"reason"`
	ExpiresAt  *string `json:"expiresAt"`
	Expired    bool    `json:"expired"`
	CreatedBy  string  `json:"createdBy"`
	UpdatedBy  string  `json:"updatedBy"`
}

// ignoreBody is a create body with the fields of over replaced.
func ignoreBody(over map[string]any) string {
	body := map[string]any{
		"vulnId": "CVE-2026-0001", "pkg": "", "repository": "", "category": "not_affected", "reason": "not reachable", "expiresAt": nil,
	}
	for k, v := range over {
		body[k] = v
	}
	b, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func (f *ignoreFix) envPath(env string) string { return "/api/env/" + env + "/vulns/ignores" }

// send makes one call as who and decodes a JSON object answer into out when out is not nil and the call succeeded.
func (f *ignoreFix) send(t *testing.T, who, method, path, body string, out any) int {
	t.Helper()
	c := f.cookies[who]
	rec := f.call(t, authReq{method: method, path: path, cookie: c[0], csrf: c[1], body: body})
	if out != nil && rec.Code < 300 {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			t.Fatalf("decode %s: %v", rec.Body, err)
		}
	}
	return rec.Code
}

// list is the ignores listed at path as who.
func (f *ignoreFix) list(t *testing.T, who, path string) (int, []ignoreResp) {
	t.Helper()
	var got struct {
		Ignores []ignoreResp `json:"ignores"`
	}
	code := f.send(t, who, http.MethodGet, path, "", &got)
	return code, got.Ignores
}

// problem is the status and problem type of one call as who.
func (f *ignoreFix) problem(t *testing.T, who, method, path, body string) (int, string) {
	t.Helper()
	c := f.cookies[who]
	rec := f.call(t, authReq{method: method, path: path, cookie: c[0], csrf: c[1], body: body})
	var p struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &p)
	return rec.Code, p.Type
}

func (f *ignoreFix) ignoreCount(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.st.Read.QueryRow(`SELECT COUNT(*) FROM vuln_ignores`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestVulnIgnoreCreateAndList(t *testing.T) {
	t.Parallel()
	f := newIgnoreFix(t)
	var got ignoreResp
	code := f.send(t, "envadmin", http.MethodPost, f.envPath(f.envID),
		ignoreBody(map[string]any{"vulnId": "cve-2026-0001", "repository": "nginx"}), &got)
	if code != http.StatusCreated {
		t.Fatalf("create = %d, want 201", code)
	}
	if got.ID == "" || got.VulnID != "CVE-2026-0001" || got.Repository != "docker.io/library/nginx" || got.Scope != "environment" ||
		got.EnvID == nil || *got.EnvID != f.envID || got.Expired || got.ExpiresAt != nil || got.Category != "not_affected" || got.Reason != "not reachable" {
		t.Fatalf("created = %+v", got)
	}
	rows := f.scanAudits(t, "vuln.ignore_created")
	if len(rows) != 1 {
		t.Fatalf("audit rows = %+v, want one", rows)
	}
	r := rows[0]
	if r.TargetType != "vuln_ignore" || r.TargetID != got.ID || r.EnvID != f.envID || r.Result != "success" {
		t.Errorf("row = %+v", r)
	}
	want := map[string]string{
		"ignore_id": got.ID, "scope": "environment", "vuln_id": "CVE-2026-0001", "pkg": "", "repository": "docker.io/library/nginx",
		"category": "not_affected", "reason": "not reachable", "expires_at": "never",
	}
	for k, v := range want {
		if r.Details[k] != v {
			t.Errorf("details[%s] = %q, want %q (all: %v)", k, r.Details[k], v, r.Details)
		}
	}
	if len(f.alerts) != 1 || f.alerts[0] != f.envID {
		t.Errorf("AlertsChanged calls = %q, want the environment once", f.alerts)
	}
	code, list := f.list(t, "viewer", f.envPath(f.envID))
	if code != http.StatusOK || len(list) != 1 || list[0].ID != got.ID {
		t.Fatalf("viewer's list = %d %+v, want the ignore", code, list)
	}
}
