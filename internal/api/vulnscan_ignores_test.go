// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ianglennon/tierplan/internal/audit"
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

// create makes an ignore with the fields of over replaced at path as who and fails the test unless it is 201.
func (f *ignoreFix) create(t *testing.T, who, path string, over map[string]any) ignoreResp {
	t.Helper()
	var got ignoreResp
	if code := f.send(t, who, http.MethodPost, path, ignoreBody(over), &got); code != http.StatusCreated {
		t.Fatalf("create as %s at %s = %d, want 201", who, path, code)
	}
	return got
}

// changeBody is a change body.
func ignoreChangeBody(category, reason string, expiresAt any) string {
	b, err := json.Marshal(map[string]any{"category": category, "reason": reason, "expiresAt": expiresAt})
	if err != nil {
		panic(err)
	}
	return string(b)
}

func TestVulnIgnoreChange(t *testing.T) {
	t.Parallel()
	f := newIgnoreFix(t)
	ig := f.create(t, "envadmin", f.envPath(f.envID), map[string]any{"repository": "nginx", "pkg": "openssl"})
	f.alerts = nil
	path := f.envPath(f.envID) + "/" + ig.ID

	var got ignoreResp
	code := f.send(t, "envadmin", http.MethodPatch, path, ignoreChangeBody("accepted_risk", "accepted by security", "2026-06-01T00:00:00Z"), &got)
	if code != http.StatusOK {
		t.Fatalf("change = %d, want 200", code)
	}
	if got.ID != ig.ID || got.Category != "accepted_risk" || got.Reason != "accepted by security" || got.ExpiresAt == nil || *got.ExpiresAt != "2026-06-01T00:00:00Z" ||
		got.Scope != "environment" || got.EnvID == nil || *got.EnvID != f.envID || got.VulnID != ig.VulnID || got.Pkg != "openssl" || got.Repository != "docker.io/library/nginx" {
		t.Fatalf("changed = %+v", got)
	}
	rows := f.scanAudits(t, "vuln.ignore_changed")
	if len(rows) != 1 {
		t.Fatalf("audit rows = %+v, want one", rows)
	}
	for k, want := range map[string]string{
		"ignore_id": ig.ID, "scope": "environment", "vuln_id": ig.VulnID, "pkg": "openssl", "repository": "docker.io/library/nginx",
		"category_from": "not_affected", "category_to": "accepted_risk", "reason_from": "not reachable", "reason_to": "accepted by security",
		"expires_at_from": "never", "expires_at_to": "2026-06-01T00:00:00Z",
	} {
		if rows[0].Details[k] != want {
			t.Errorf("details[%s] = %q, want %q (all: %v)", k, rows[0].Details[k], want, rows[0].Details)
		}
	}
	if rows[0].EnvID != f.envID || rows[0].TargetID != ig.ID || rows[0].TargetType != "vuln_ignore" {
		t.Errorf("row = %+v", rows[0])
	}
	if len(f.alerts) != 1 || f.alerts[0] != f.envID {
		t.Errorf("AlertsChanged calls = %q, want the environment once", f.alerts)
	}

	// Only the reason changes: only the reason is named, and the same values again write and tell nothing.
	if code := f.send(t, "envadmin", http.MethodPatch, path, ignoreChangeBody("accepted_risk", "reviewed again", "2026-06-01T00:00:00Z"), nil); code != http.StatusOK {
		t.Fatalf("reason-only change = %d", code)
	}
	rows = f.scanAudits(t, "vuln.ignore_changed")
	if len(rows) != 2 {
		t.Fatalf("audit rows = %d, want 2", len(rows))
	}
	d := rows[1].Details
	if d["reason_from"] != "accepted by security" || d["reason_to"] != "reviewed again" {
		t.Errorf("details = %v", d)
	}
	for _, k := range []string{"category_from", "category_to", "expires_at_from", "expires_at_to"} {
		if _, ok := d[k]; ok {
			t.Errorf("details = %v, want no %s for a field that did not change", d, k)
		}
	}
	calls := len(f.alerts)
	if code := f.send(t, "envadmin", http.MethodPatch, path, ignoreChangeBody("accepted_risk", "reviewed again", "2026-06-01T00:00:00Z"), nil); code != http.StatusOK {
		t.Fatalf("no-op change = %d", code)
	}
	if n := len(f.scanAudits(t, "vuln.ignore_changed")); n != 2 || len(f.alerts) != calls {
		t.Errorf("a change of nothing wrote %d rows and %d calls, want 2 and %d", n, len(f.alerts), calls)
	}
}

func TestVulnIgnoreRemove(t *testing.T) {
	t.Parallel()
	f := newIgnoreFix(t)
	ig := f.create(t, "envadmin", f.envPath(f.envID), map[string]any{"expiresAt": "2026-06-01T00:00:00Z"})
	f.alerts = nil
	path := f.envPath(f.envID) + "/" + ig.ID
	if code := f.send(t, "envadmin", http.MethodDelete, path, "", nil); code != http.StatusNoContent {
		t.Fatalf("delete = %d, want 204", code)
	}
	rows := f.scanAudits(t, "vuln.ignore_removed")
	if len(rows) != 1 || rows[0].TargetID != ig.ID || rows[0].EnvID != f.envID || rows[0].Details["reason"] != "not reachable" ||
		rows[0].Details["expires_at"] != "2026-06-01T00:00:00Z" || rows[0].Details["category"] != "not_affected" {
		t.Fatalf("audit rows = %+v", rows)
	}
	if len(f.alerts) != 1 || f.alerts[0] != f.envID {
		t.Errorf("AlertsChanged calls = %q, want the environment once", f.alerts)
	}
	if _, list := f.list(t, "viewer", f.envPath(f.envID)); len(list) != 0 {
		t.Errorf("list = %+v, want it empty", list)
	}
	if code, typ := f.problem(t, "envadmin", http.MethodDelete, path, ""); code != http.StatusNotFound || typ != "ignore_not_found" {
		t.Errorf("second delete = %d %s, want 404 ignore_not_found", code, typ)
	}
	if code, typ := f.problem(t, "envadmin", http.MethodPatch, path, ignoreChangeBody("mitigated", "x", nil)); code != http.StatusNotFound || typ != "ignore_not_found" {
		t.Errorf("change of a removed ignore = %d %s, want 404 ignore_not_found", code, typ)
	}
}

func TestVulnIgnoreEnvRoutesStayInTheirEnvironment(t *testing.T) {
	t.Parallel()
	f := newIgnoreFix(t)
	other := f.create(t, "env2admin", f.envPath(f.env2), map[string]any{"vulnId": "CVE-2026-0002"})
	all := f.create(t, "admin", "/api/vulns/ignores", map[string]any{"vulnId": "CVE-2026-0003"})
	for name, id := range map[string]string{"another environment's": other.ID, "an all-environment": all.ID} {
		path := f.envPath(f.envID) + "/" + id
		if code, typ := f.problem(t, "admin", http.MethodPatch, path, ignoreChangeBody("mitigated", "changed", nil)); code != http.StatusNotFound || typ != "ignore_not_found" {
			t.Errorf("PATCH of %s ignore = %d %s, want 404 ignore_not_found", name, code, typ)
		}
		if code, typ := f.problem(t, "admin", http.MethodDelete, path, ""); code != http.StatusNotFound || typ != "ignore_not_found" {
			t.Errorf("DELETE of %s ignore = %d %s, want 404 ignore_not_found", name, code, typ)
		}
	}
	if n := f.ignoreCount(t); n != 2 {
		t.Errorf("ignores = %d, want both still there", n)
	}
	if n := len(f.scanAudits(t, "vuln.ignore_changed")) + len(f.scanAudits(t, "vuln.ignore_removed")); n != 0 {
		t.Errorf("%d audit rows of changes, want none", n)
	}
	var s struct{ Reason string }
	if err := f.st.Read.QueryRow(`SELECT reason FROM vuln_ignores WHERE id = ?`, other.ID).Scan(&s.Reason); err != nil || s.Reason != "not reachable" {
		t.Errorf("another environment's reason = %q, %v, want it unchanged", s.Reason, err)
	}
}

func TestVulnIgnoreAllNeedsIgnoreAll(t *testing.T) {
	t.Parallel()
	f := newIgnoreFix(t)
	// An Env Admin of every environment holds vulns.ignore in each, but not vulns.ignore_all.
	if code := f.send(t, "alladmin", http.MethodPost, "/api/vulns/ignores", ignoreBody(nil), nil); code != http.StatusForbidden {
		t.Errorf("POST /api/vulns/ignores as an env admin = %d, want 403", code)
	}
	if code, _ := f.list(t, "alladmin", "/api/vulns/ignores"); code != http.StatusForbidden {
		t.Errorf("GET /api/vulns/ignores as an env admin = %d, want 403", code)
	}
	if f.ignoreCount(t) != 0 || len(f.alerts) != 0 {
		t.Fatalf("a refused create stored %d ignores and told %q", f.ignoreCount(t), f.alerts)
	}

	all := f.create(t, "admin", "/api/vulns/ignores", map[string]any{"repository": "nginx"})
	if all.Scope != "all" || all.EnvID != nil || all.Repository != "docker.io/library/nginx" {
		t.Fatalf("created = %+v, want scope all and no environment", all)
	}
	if len(f.alerts) != 1 || f.alerts[0] != "" {
		t.Errorf("AlertsChanged calls = %q, want one with \"\"", f.alerts)
	}
	rows := f.scanAudits(t, "vuln.ignore_created")
	if len(rows) != 1 || rows[0].EnvID != "" || rows[0].Details["scope"] != "all" {
		t.Errorf("audit rows = %+v, want one of scope all with no environment", rows)
	}
	if _, list := f.list(t, "admin", "/api/vulns/ignores"); len(list) != 1 || list[0].ID != all.ID {
		t.Errorf("admin's all-environment list = %+v", list)
	}
	// A non-admin reads it through the environment's own list.
	for _, who := range []string{"alladmin", "viewer"} {
		code, list := f.list(t, who, f.envPath(f.envID))
		if code != http.StatusOK || len(list) != 1 || list[0].ID != all.ID || list[0].Scope != "all" || list[0].EnvID != nil {
			t.Errorf("%s's list of the environment = %d %+v, want the all-environment ignore", who, code, list)
		}
	}
	// An environment's ignore is not reachable through the all-environment routes.
	own := f.create(t, "envadmin", f.envPath(f.envID), map[string]any{"vulnId": "CVE-2026-0009"})
	if code, typ := f.problem(t, "admin", http.MethodPatch, "/api/vulns/ignores/"+own.ID, ignoreChangeBody("mitigated", "x", nil)); code != http.StatusNotFound || typ != "ignore_not_found" {
		t.Errorf("PATCH of an environment ignore = %d %s, want 404 ignore_not_found", code, typ)
	}
	if code, typ := f.problem(t, "admin", http.MethodDelete, "/api/vulns/ignores/"+own.ID, ""); code != http.StatusNotFound || typ != "ignore_not_found" {
		t.Errorf("DELETE of an environment ignore = %d %s, want 404 ignore_not_found", code, typ)
	}
	// An all-environment ignore is changed and removed with vulns.ignore_all only.
	for _, who := range []string{"alladmin", "envadmin"} {
		if code := f.send(t, who, http.MethodPatch, "/api/vulns/ignores/"+all.ID, ignoreChangeBody("mitigated", "x", nil), nil); code != http.StatusForbidden {
			t.Errorf("PATCH as %s = %d, want 403", who, code)
		}
		if code := f.send(t, who, http.MethodDelete, "/api/vulns/ignores/"+all.ID, "", nil); code != http.StatusForbidden {
			t.Errorf("DELETE as %s = %d, want 403", who, code)
		}
	}
	f.alerts = nil
	var got ignoreResp
	if code := f.send(t, "admin", http.MethodPatch, "/api/vulns/ignores/"+all.ID, ignoreChangeBody("mitigated", "compensating control", nil), &got); code != http.StatusOK ||
		got.Category != "mitigated" || got.Scope != "all" || got.EnvID != nil {
		t.Fatalf("admin's change = %d %+v", code, got)
	}
	if code := f.send(t, "admin", http.MethodDelete, "/api/vulns/ignores/"+all.ID, "", nil); code != http.StatusNoContent {
		t.Fatalf("admin's delete = %d, want 204", code)
	}
	if len(f.alerts) != 2 || f.alerts[0] != "" || f.alerts[1] != "" {
		t.Errorf("AlertsChanged calls = %q, want two with \"\"", f.alerts)
	}
	if n := len(f.scanAudits(t, "vuln.ignore_removed")); n != 1 {
		t.Errorf("removal rows = %d, want 1", n)
	}
}

func TestVulnIgnoreBounds(t *testing.T) {
	t.Parallel()
	if vulnscan.MaxIgnoreReasonRunes*utf8.UTFMax > audit.MaxIgnoreReasonDetail {
		t.Fatalf("a reason of %d runes may take %d bytes, more than the %d the audit rows keep", vulnscan.MaxIgnoreReasonRunes,
			vulnscan.MaxIgnoreReasonRunes*utf8.UTFMax, audit.MaxIgnoreReasonDetail)
	}
	f := newIgnoreFix(t)
	path := f.envPath(f.envID)
	first, second := strings.Repeat("\U0001F980", 500), strings.Repeat("\U0001F40C", 500)
	if len(first) != audit.MaxIgnoreReasonDetail {
		t.Fatalf("the test reason is %d bytes, want %d", len(first), audit.MaxIgnoreReasonDetail)
	}

	t.Run("500 four-byte characters are kept whole in every audit row", func(t *testing.T) {
		ig := f.create(t, "envadmin", path, map[string]any{"reason": first})
		if ig.Reason != first {
			t.Fatalf("created reason = %d bytes, want the %d sent", len(ig.Reason), len(first))
		}
		if rows := f.scanAudits(t, "vuln.ignore_created"); len(rows) != 1 || rows[0].Details["reason"] != first {
			t.Fatalf("created row = %+v, want the reason in full", rows)
		}
		if code := f.send(t, "envadmin", http.MethodPatch, path+"/"+ig.ID, ignoreChangeBody("not_affected", second, nil), nil); code != http.StatusOK {
			t.Fatalf("change to another 500 character reason = %d, want 200", code)
		}
		rows := f.scanAudits(t, "vuln.ignore_changed")
		if len(rows) != 1 || rows[0].Details["reason_from"] != first || rows[0].Details["reason_to"] != second {
			t.Fatalf("changed row = %+v, want reason_from and reason_to in full", rows)
		}
		if code := f.send(t, "envadmin", http.MethodDelete, path+"/"+ig.ID, "", nil); code != http.StatusNoContent {
			t.Fatalf("delete = %d", code)
		}
		if rows := f.scanAudits(t, "vuln.ignore_removed"); len(rows) != 1 || rows[0].Details["reason"] != second {
			t.Fatalf("removed row = %+v, want the new reason in full", rows)
		}
	})

	t.Run("a reason that is too long, empty or on several lines is refused and writes nothing", func(t *testing.T) {
		before := f.ignoreCount(t)
		created := len(f.scanAudits(t, "vuln.ignore_created"))
		// The schema refuses the first two before the route runs; the route refuses control characters.
		for name, c := range map[string]struct{ reason, typ string }{
			"501 characters": {strings.Repeat("\u00e9", 501), ""}, "empty": {"", ""},
			"a line break": {"one\ntwo", "invalid_ignore"}, "a tab": {"one\ttwo", "invalid_ignore"}, "NUL": {"one\u0000two", "invalid_ignore"},
		} {
			code, typ := f.problem(t, "envadmin", http.MethodPost, path, ignoreBody(map[string]any{"reason": c.reason}))
			if code != http.StatusUnprocessableEntity || (c.typ != "" && typ != c.typ) {
				t.Errorf("%s: create = %d %s, want 422 %s", name, code, typ, c.typ)
			}
		}
		if f.ignoreCount(t) != before || len(f.scanAudits(t, "vuln.ignore_created")) != created {
			t.Errorf("a refused reason wrote a row")
		}
	})

	t.Run("a change with a bad reason changes nothing", func(t *testing.T) {
		ig := f.create(t, "envadmin", path, map[string]any{"vulnId": "CVE-2026-0100"})
		changed := len(f.scanAudits(t, "vuln.ignore_changed"))
		if code, _ := f.problem(t, "envadmin", http.MethodPatch, path+"/"+ig.ID, ignoreChangeBody("not_affected", strings.Repeat("\u00e9", 501), nil)); code != http.StatusUnprocessableEntity {
			t.Errorf("PATCH with 501 characters = %d, want 422", code)
		}
		if code, typ := f.problem(t, "envadmin", http.MethodPatch, path+"/"+ig.ID, ignoreChangeBody("not_affected", "a\nb", nil)); code != http.StatusUnprocessableEntity || typ != "invalid_ignore" {
			t.Errorf("PATCH with a line break = %d %s, want 422 invalid_ignore", code, typ)
		}
		var reason string
		if err := f.st.Read.QueryRow(`SELECT reason FROM vuln_ignores WHERE id = ?`, ig.ID).Scan(&reason); err != nil || reason != "not reachable" {
			t.Errorf("stored reason = %q, %v, want it unchanged", reason, err)
		}
		if len(f.scanAudits(t, "vuln.ignore_changed")) != changed {
			t.Errorf("a refused change wrote an audit row")
		}
	})

	t.Run("a category outside the three is refused", func(t *testing.T) {
		if code, _ := f.problem(t, "envadmin", http.MethodPost, path, ignoreBody(map[string]any{"category": "fixed", "vulnId": "CVE-2026-0101"})); code != http.StatusUnprocessableEntity {
			t.Errorf("category fixed = %d, want 422", code)
		}
	})

	t.Run("the expiry window is exact", func(t *testing.T) {
		now := f.clk.now()
		at := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339Nano) }
		if code, typ := f.problem(t, "envadmin", http.MethodPost, path, ignoreBody(map[string]any{"vulnId": "CVE-2026-0102", "expiresAt": at(0)})); code != http.StatusUnprocessableEntity || typ != "invalid_ignore_expiry" {
			t.Errorf("an expiry of now = %d %s, want 422 invalid_ignore_expiry", code, typ)
		}
		f.create(t, "envadmin", path, map[string]any{"vulnId": "CVE-2026-0103", "expiresAt": at(vulnscan.MaxIgnoreHorizon)})
		if code, typ := f.problem(t, "envadmin", http.MethodPost, path, ignoreBody(map[string]any{"vulnId": "CVE-2026-0104", "expiresAt": at(vulnscan.MaxIgnoreHorizon + time.Nanosecond)})); code != http.StatusUnprocessableEntity || typ != "invalid_ignore_expiry" {
			t.Errorf("an expiry a nanosecond past the window = %d %s, want 422 invalid_ignore_expiry", code, typ)
		}
	})
}

func TestVulnIgnoreExpiryRoundTrip(t *testing.T) {
	t.Parallel()
	f := newIgnoreFix(t)
	const sent, want = "2027-03-01T10:20:30.123456789+02:00", "2027-03-01T08:20:30.123456789Z"
	ig := f.create(t, "envadmin", f.envPath(f.envID), map[string]any{"expiresAt": sent})
	if ig.ExpiresAt == nil || *ig.ExpiresAt != want {
		t.Fatalf("created expiresAt = %v, want %s", ig.ExpiresAt, want)
	}
	var stored int64
	if err := f.st.Read.QueryRow(`SELECT expires_at FROM vuln_ignores WHERE id = ?`, ig.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if wantNanos := time.Date(2027, 3, 1, 8, 20, 30, 123456789, time.UTC).UnixNano(); stored != wantNanos {
		t.Errorf("stored expires_at = %d, want %d (the same instant in UTC nanoseconds)", stored, wantNanos)
	}
	_, list := f.list(t, "viewer", f.envPath(f.envID))
	if len(list) != 1 || list[0].ExpiresAt == nil || *list[0].ExpiresAt != want {
		t.Errorf("listed = %+v, want expiresAt %s", list, want)
	}
	if rows := f.scanAudits(t, "vuln.ignore_created"); len(rows) != 1 || rows[0].Details["expires_at"] != want {
		t.Errorf("audit rows = %+v, want expires_at %s", rows, want)
	}
}

func TestVulnIgnoreConflict(t *testing.T) {
	t.Parallel()
	f := newIgnoreFix(t)
	path := f.envPath(f.envID)
	f.create(t, "envadmin", path, map[string]any{"pkg": "openssl", "repository": "nginx"})
	if code, typ := f.problem(t, "envadmin", http.MethodPost, path, ignoreBody(map[string]any{"pkg": "openssl", "repository": "nginx:1.27", "reason": "another reason"})); code != http.StatusConflict || typ != "ignore_exists" {
		t.Errorf("an identical ignore = %d %s, want 409 ignore_exists", code, typ)
	}
	if _, list := f.list(t, "viewer", path); len(list) != 1 {
		t.Errorf("list = %d ignores, want one", len(list))
	}
	if n := len(f.scanAudits(t, "vuln.ignore_created")); n != 1 {
		t.Errorf("created rows = %d, want 1", n)
	}
	f.create(t, "envadmin", path, map[string]any{"pkg": "zlib", "repository": "nginx"})
	if _, list := f.list(t, "viewer", path); len(list) != 2 {
		t.Errorf("list = %d ignores, want two", len(list))
	}
}

// A change that would bring an expired ignore back as a second identical active one is the same 409 a create gets.
func TestVulnIgnoreChangeConflict(t *testing.T) {
	t.Parallel()
	f := newIgnoreFix(t)
	path := f.envPath(f.envID)
	old := f.create(t, "envadmin", path, map[string]any{"pkg": "openssl", "repository": "nginx", "expiresAt": "2027-06-01T00:00:00Z"})
	if _, err := f.st.Write.Exec(`UPDATE vuln_ignores SET expires_at = 1 WHERE id = ?`, old.ID); err != nil { // it expired
		t.Fatal(err)
	}
	f.create(t, "envadmin", path, map[string]any{"pkg": "openssl", "repository": "nginx"}) // the identical one, allowed now
	f.alerts = nil

	for name, expiresAt := range map[string]any{"no expiry": nil, "a new expiry": "2027-09-01T00:00:00Z"} {
		code, typ := f.problem(t, "envadmin", http.MethodPatch, path+"/"+old.ID, ignoreChangeBody("not_affected", "not reachable", expiresAt))
		if code != http.StatusConflict || typ != "ignore_exists" {
			t.Errorf("%s: change of the expired ignore = %d %s, want 409 ignore_exists", name, code, typ)
		}
	}
	var stored int64
	if err := f.st.Read.QueryRow(`SELECT expires_at FROM vuln_ignores WHERE id = ?`, old.ID).Scan(&stored); err != nil || stored != 1 {
		t.Errorf("stored expires_at = %d, %v; want the refused ignore left as it was", stored, err)
	}
	if n := len(f.scanAudits(t, "vuln.ignore_changed")); n != 0 || len(f.alerts) != 0 {
		t.Errorf("a refused change wrote %d audit rows and %d alert calls, want none", n, len(f.alerts))
	}
}

func TestVulnIgnoreListOrder(t *testing.T) {
	t.Parallel()
	f := newIgnoreFix(t)
	path := f.envPath(f.envID)
	a := f.create(t, "envadmin", path, map[string]any{"vulnId": "CVE-2026-0002"})
	b := f.create(t, "envadmin", path, map[string]any{"vulnId": "CVE-2026-0001", "pkg": "z"})
	all := f.create(t, "admin", "/api/vulns/ignores", map[string]any{"vulnId": "CVE-2026-0001", "pkg": "a"})
	c := f.create(t, "envadmin", path, map[string]any{"vulnId": "CVE-2026-0001", "pkg": "a"})
	e := f.create(t, "envadmin", path, map[string]any{"vulnId": "CVE-2026-0003", "expiresAt": f.clk.now().Add(time.Hour).Format(time.RFC3339)})
	if _, err := f.st.Write.Exec(`UPDATE vuln_ignores SET expires_at = ? WHERE id = ?`, f.clk.now().Add(-time.Hour).UnixNano(), e.ID); err != nil {
		t.Fatal(err)
	}
	code, list := f.list(t, "viewer", path)
	if code != http.StatusOK {
		t.Fatalf("list = %d", code)
	}
	var got []string
	for _, ig := range list {
		got = append(got, ig.ID)
	}
	want := []string{c.ID, all.ID, b.ID, a.ID, e.ID}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("order = %v, want %v (vuln ID, package, the environment's own before every environment's)", got, want)
	}
	for _, ig := range list {
		if ig.Expired != (ig.ID == e.ID) {
			t.Errorf("ignore %s expired = %v, want %v", ig.ID, ig.Expired, ig.ID == e.ID)
		}
	}
}

func TestVulnIgnoreListNeverNamesAnotherEnvironment(t *testing.T) {
	t.Parallel()
	f := newIgnoreFix(t)
	own := f.create(t, "envadmin", f.envPath(f.envID), map[string]any{"vulnId": "CVE-2026-0001"})
	other := f.create(t, "env2admin", f.envPath(f.env2), map[string]any{"vulnId": "CVE-2026-0002", "reason": "lab only"})
	all := f.create(t, "admin", "/api/vulns/ignores", map[string]any{"vulnId": "CVE-2026-0003"})
	c := f.cookies["viewer"]
	rec := f.call(t, authReq{method: http.MethodGet, path: f.envPath(f.envID), cookie: c[0]})
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d", rec.Code)
	}
	for _, leak := range []string{f.env2, other.ID, "lab only", "CVE-2026-0002"} {
		if strings.Contains(rec.Body.String(), leak) {
			t.Errorf("the list of the first environment contains %q: %s", leak, rec.Body)
		}
	}
	_, list := f.list(t, "viewer", f.envPath(f.envID))
	if len(list) != 2 {
		t.Fatalf("list = %+v, want the environment's own and the all-environment one", list)
	}
	for _, ig := range list {
		switch ig.ID {
		case own.ID:
			if ig.EnvID == nil || *ig.EnvID != f.envID || ig.Scope != "environment" {
				t.Errorf("own = %+v", ig)
			}
		case all.ID:
			if ig.EnvID != nil || ig.Scope != "all" {
				t.Errorf("all-environment ignore = %+v, want no environment", ig)
			}
		default:
			t.Errorf("unexpected ignore %+v", ig)
		}
	}
	for _, who := range []string{"stranger", "viewer", "envadmin"} {
		if code, typ := f.problem(t, who, http.MethodGet, f.envPath(f.env2), ""); code != http.StatusNotFound || typ != "environment_not_found" {
			t.Errorf("%s listing the second environment = %d %s, want 404 environment_not_found", who, code, typ)
		}
	}
}

func TestVulnIgnorePermissions(t *testing.T) {
	t.Parallel()
	f := newIgnoreFix(t)
	path := f.envPath(f.envID)
	ig := f.create(t, "envadmin", path, nil)
	for _, who := range []string{"viewer", "operator"} {
		if code := f.send(t, who, http.MethodPost, path, ignoreBody(map[string]any{"vulnId": "CVE-2026-0200"}), nil); code != http.StatusForbidden {
			t.Errorf("%s POST = %d, want 403", who, code)
		}
		if code := f.send(t, who, http.MethodPatch, path+"/"+ig.ID, ignoreChangeBody("mitigated", "x", nil), nil); code != http.StatusForbidden {
			t.Errorf("%s PATCH = %d, want 403", who, code)
		}
		if code := f.send(t, who, http.MethodDelete, path+"/"+ig.ID, "", nil); code != http.StatusForbidden {
			t.Errorf("%s DELETE = %d, want 403", who, code)
		}
	}
	if f.ignoreCount(t) != 1 || len(f.scanAudits(t, "vuln.ignore_changed"))+len(f.scanAudits(t, "vuln.ignore_removed")) != 0 {
		t.Fatalf("a refused write changed something")
	}
	if code := f.send(t, "envadmin", http.MethodPost, path, ignoreBody(map[string]any{"vulnId": "CVE-2026-0200"}), nil); code != http.StatusCreated {
		t.Errorf("env admin POST = %d, want 201", code)
	}
	if code := f.send(t, "envadmin", http.MethodPatch, path+"/"+ig.ID, ignoreChangeBody("mitigated", "x", nil), nil); code != http.StatusOK {
		t.Errorf("env admin PATCH = %d, want 200", code)
	}
	if code := f.send(t, "envadmin", http.MethodDelete, path+"/"+ig.ID, "", nil); code != http.StatusNoContent {
		t.Errorf("env admin DELETE = %d, want 204", code)
	}
}
