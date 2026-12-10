// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/schedule"
	"github.com/ianglennon/tierplan/internal/vulnscan"
)

// The scan policy routes (Phase 32, D-17, D-22, D-23, D-24, D-03b): the instance defaults with the queue caps, and each
// environment's overrides. The policy store is the real one over the fixture's database; the change hook is a counter.

type vulnScanFix struct {
	*authFixture
	// changed counts the calls of VulnScanDeps.Changed.
	changed int
}

// attachVulnScan registers the scan service routes on f, which may be a fixture with environments.
func attachVulnScan(t *testing.T, f *authFixture) *vulnScanFix {
	t.Helper()
	v := &vulnScanFix{authFixture: f}
	f.vulnscan = &api.VulnScanDeps{
		Policy:  &vulnscan.PolicyStore{Q: f.st.Q, W: f.st.Write},
		Envs:    f.envSvc,
		Changed: func(context.Context) { v.changed++ },
		Now:     f.clk.now,
	}
	f.h = f.build(t)
	return v
}

// scanAudit is one audit row of the scan policy actions with its details.
type scanAudit struct {
	TargetType, TargetID, EnvID, Result string
	Details                             map[string]string
}

func (f *authFixture) scanAudits(t *testing.T, action string) []scanAudit {
	t.Helper()
	rows, err := f.st.Read.Query(`SELECT target_type, target_id, COALESCE(env_id, ''), result, COALESCE(details, '{}')
		FROM audit_log WHERE action = ? ORDER BY seq`, action)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []scanAudit
	for rows.Next() {
		var r scanAudit
		var details string
		if err := rows.Scan(&r.TargetType, &r.TargetID, &r.EnvID, &r.Result, &details); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(details), &r.Details); err != nil {
			t.Fatalf("details %q: %v", details, err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// scanDefaultsResp is the answer of GET and PUT /api/settings/vulns/scan.
type scanDefaultsResp struct {
	Enabled            bool    `json:"enabled"`
	Schedule           string  `json:"schedule"`
	SchedulePreset     string  `json:"schedulePreset"`
	MemoryBytes        int64   `json:"memoryBytes"`
	NanoCPUs           int64   `json:"nanoCpus"`
	MaxImageBytes      int64   `json:"maxImageBytes"`
	BudgetSeconds      int64   `json:"budgetSeconds"`
	EnvCap             int     `json:"envCap"`
	GlobalCap          int     `json:"globalCap"`
	RematchConcurrency int     `json:"rematchConcurrency"`
	NotifyMin          float64 `json:"notifyMin"`
	BlockMin           float64 `json:"blockMin"`
	BlockEnabled       bool    `json:"blockEnabled"`
	OverrideAllowed    bool    `json:"overrideAllowed"`
	Version            int64   `json:"version"`
}

// scanDefaultsBody is the seeded defaults with the fields of over replaced, as a save body at version.
func scanDefaultsBody(version int64, over map[string]any) string {
	body := map[string]any{
		"enabled": false, "schedule": "30 3 * * *", "schedulePreset": "daily", "memoryBytes": 0, "nanoCpus": 0,
		"maxImageBytes": 0, "budgetSeconds": 0, "envCap": 2, "globalCap": 4, "rematchConcurrency": 2, "version": version,
		"notifyMin": 7.0, "blockMin": 9.0, "blockEnabled": false, "overrideAllowed": true,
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

func (v *vulnScanFix) putDefaults(t *testing.T, cookie, csrf, body string) (int, scanDefaultsResp) {
	t.Helper()
	rec := v.call(t, authReq{method: http.MethodPut, path: "/api/settings/vulns/scan", cookie: cookie, csrf: csrf, body: body})
	var got scanDefaultsResp
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode %s: %v", rec.Body, err)
		}
	}
	return rec.Code, got
}

func TestVulnScanDefaults(t *testing.T) {
	t.Parallel()
	t.Run("an instance admin reads the seeded defaults", func(t *testing.T) {
		t.Parallel()
		v := attachVulnScan(t, newAuthFixture(t, config.Config{}))
		cookie, _ := v.signIn(t, "admin", false)
		rec := v.call(t, authReq{method: http.MethodGet, path: "/api/settings/vulns/scan", cookie: cookie})
		if rec.Code != http.StatusOK {
			t.Fatalf("get = %d %s", rec.Code, rec.Body)
		}
		var got scanDefaultsResp
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		want := scanDefaultsResp{Schedule: "30 3 * * *", SchedulePreset: "daily", EnvCap: 2, GlobalCap: 4, RematchConcurrency: 2, NotifyMin: 7, BlockMin: 9, OverrideAllowed: true, Version: 1}
		if got != want {
			t.Fatalf("defaults = %+v, want %+v", got, want)
		}
	})

	t.Run("turning scanning on is audited and told to the service", func(t *testing.T) {
		t.Parallel()
		v := attachVulnScan(t, newAuthFixture(t, config.Config{}))
		cookie, csrf := v.signIn(t, "admin", false)
		code, got := v.putDefaults(t, cookie, csrf, scanDefaultsBody(1, map[string]any{"enabled": true}))
		if code != http.StatusOK || !got.Enabled || got.Version != 2 {
			t.Fatalf("put = %d %+v, want 200, enabled, version 2", code, got)
		}
		rows := v.scanAudits(t, "vuln.scan_defaults_changed")
		if len(rows) != 1 {
			t.Fatalf("audit rows = %+v, want one", rows)
		}
		r := rows[0]
		if r.TargetType != "vulnscan" || r.TargetID != "vulnscan" || r.EnvID != "" || r.Result != "success" {
			t.Errorf("row = %+v, want an instance level success row", r)
		}
		if len(r.Details) != 2 || r.Details["enabled_from"] != "false" || r.Details["enabled_to"] != "true" {
			t.Errorf("details = %v, want exactly enabled_from false and enabled_to true", r.Details)
		}
		if v.changed != 1 {
			t.Errorf("Changed called %d times, want once", v.changed)
		}
	})

	t.Run("every changed field is named with its old and new value", func(t *testing.T) {
		t.Parallel()
		v := attachVulnScan(t, newAuthFixture(t, config.Config{}))
		cookie, csrf := v.signIn(t, "admin", false)
		code, _ := v.putDefaults(t, cookie, csrf, scanDefaultsBody(1, map[string]any{
			"schedule": "0 */6 * * *", "schedulePreset": "every_6h", "memoryBytes": 1 << 30, "envCap": 3, "globalCap": 6, "rematchConcurrency": 4,
		}))
		if code != http.StatusOK {
			t.Fatalf("put = %d", code)
		}
		rows := v.scanAudits(t, "vuln.scan_defaults_changed")
		if len(rows) != 1 {
			t.Fatalf("audit rows = %+v, want one", rows)
		}
		for k, want := range map[string]string{
			"schedule_from": "30 3 * * *", "schedule_to": "0 */6 * * *", "schedule_preset_from": "daily", "schedule_preset_to": "every_6h",
			"memory_bytes_from": "0", "memory_bytes_to": "1073741824", "env_cap_from": "2", "env_cap_to": "3",
			"global_cap_from": "4", "global_cap_to": "6", "rematch_concurrency_from": "2", "rematch_concurrency_to": "4",
		} {
			if rows[0].Details[k] != want {
				t.Errorf("details[%s] = %q, want %q (all: %v)", k, rows[0].Details[k], want, rows[0].Details)
			}
		}
		if _, ok := rows[0].Details["enabled_from"]; ok {
			t.Errorf("details = %v, want no entry for a field that did not change", rows[0].Details)
		}
	})

	t.Run("a stale version is 409 and stores nothing", func(t *testing.T) {
		t.Parallel()
		v := attachVulnScan(t, newAuthFixture(t, config.Config{}))
		cookie, csrf := v.signIn(t, "admin", false)
		if code, _ := v.putDefaults(t, cookie, csrf, scanDefaultsBody(7, map[string]any{"enabled": true})); code != http.StatusConflict {
			t.Fatalf("a stale save = %d, want 409", code)
		}
		if n := len(v.scanAudits(t, "vuln.scan_defaults_changed")); n != 0 || v.changed != 0 {
			t.Errorf("audit rows = %d, Changed calls = %d, want none", n, v.changed)
		}
	})

	t.Run("of two saves that read the same version the first wins", func(t *testing.T) {
		t.Parallel()
		v := attachVulnScan(t, newAuthFixture(t, config.Config{}))
		cookie, csrf := v.signIn(t, "admin", false)
		if code, _ := v.putDefaults(t, cookie, csrf, scanDefaultsBody(1, map[string]any{"envCap": 3})); code != http.StatusOK {
			t.Fatalf("first save = %d, want 200", code)
		}
		if code, _ := v.putDefaults(t, cookie, csrf, scanDefaultsBody(1, map[string]any{"envCap": 5})); code != http.StatusConflict {
			t.Fatalf("second save = %d, want 409", code)
		}
		got := v.getDefaults(t, cookie)
		if got.EnvCap != 3 || got.Version != 2 {
			t.Errorf("defaults = %+v, want the first save's envCap 3 at version 2", got)
		}
	})

	t.Run("a value out of range is 422 and stores nothing", func(t *testing.T) {
		t.Parallel()
		v := attachVulnScan(t, newAuthFixture(t, config.Config{}))
		cookie, csrf := v.signIn(t, "admin", false)
		for name, over := range map[string]map[string]any{
			"envCap 0":              {"envCap": 0},
			"envCap 17":             {"envCap": 17},
			"globalCap 0":           {"globalCap": 0},
			"rematch concurrency 9": {"rematchConcurrency": 9},
			"negative memory":       {"memoryBytes": -1},
			"budget past a day":     {"budgetSeconds": 86401},
			"budget overflowing":    {"budgetSeconds": int64(9223372036854775807)},
			"ten minute schedule":   {"schedule": "*/10 * * * *", "schedulePreset": "custom"},
			"not a schedule":        {"schedule": "whenever", "schedulePreset": "custom"},
		} {
			if code, _ := v.putDefaults(t, cookie, csrf, scanDefaultsBody(1, over)); code != http.StatusUnprocessableEntity {
				t.Errorf("%s: %d, want 422", name, code)
			}
		}
		if got := v.getDefaults(t, cookie); got.Version != 1 || v.changed != 0 {
			t.Errorf("defaults = %+v, Changed calls = %d, want the seed untouched", got, v.changed)
		}
	})

	t.Run("a schedule at the one hour minimum is accepted", func(t *testing.T) {
		t.Parallel()
		v := attachVulnScan(t, newAuthFixture(t, config.Config{}))
		cookie, csrf := v.signIn(t, "admin", false)
		code, got := v.putDefaults(t, cookie, csrf, scanDefaultsBody(1, map[string]any{"schedule": "0 * * * *", "schedulePreset": "hourly"}))
		if code != http.StatusOK || got.Schedule != "0 * * * *" || got.SchedulePreset != "hourly" {
			t.Fatalf("put = %d %+v, want the hourly schedule saved", code, got)
		}
	})

	t.Run("a save that changes nothing is 200 with no audit row and no hook", func(t *testing.T) {
		t.Parallel()
		v := attachVulnScan(t, newAuthFixture(t, config.Config{}))
		cookie, csrf := v.signIn(t, "admin", false)
		code, got := v.putDefaults(t, cookie, csrf, scanDefaultsBody(1, nil))
		if code != http.StatusOK || got.Version != 1 {
			t.Fatalf("put = %d %+v, want 200 at version 1", code, got)
		}
		if n := len(v.scanAudits(t, "vuln.scan_defaults_changed")); n != 0 || v.changed != 0 {
			t.Errorf("audit rows = %d, Changed calls = %d, want none", n, v.changed)
		}
	})

	t.Run("a field the contract does not have is refused", func(t *testing.T) {
		t.Parallel()
		v := attachVulnScan(t, newAuthFixture(t, config.Config{}))
		cookie, csrf := v.signIn(t, "admin", false)
		if code, _ := v.putDefaults(t, cookie, csrf, scanDefaultsBody(1, map[string]any{"shareResults": false})); code != http.StatusUnprocessableEntity {
			t.Errorf("an unknown field = %d, want 422", code)
		}
	})

	t.Run("someone who is not an instance admin gets 403 on both", func(t *testing.T) {
		t.Parallel()
		v := attachVulnScan(t, newAuthFixture(t, config.Config{}))
		v.addUser(t, "bob", false)
		cookie, csrf := v.signIn(t, "bob", false)
		if rec := v.call(t, authReq{method: http.MethodGet, path: "/api/settings/vulns/scan", cookie: cookie}); rec.Code != http.StatusForbidden {
			t.Errorf("get = %d, want 403", rec.Code)
		}
		if code, _ := v.putDefaults(t, cookie, csrf, scanDefaultsBody(1, map[string]any{"enabled": true})); code != http.StatusForbidden {
			t.Errorf("put = %d, want 403", code)
		}
		if v.changed != 0 {
			t.Errorf("Changed calls = %d, want none", v.changed)
		}
	})

	t.Run("without a policy store the routes answer 503", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		f.vulnscan = &api.VulnScanDeps{}
		f.h = f.build(t)
		cookie, _ := f.signIn(t, "admin", false)
		if rec := f.call(t, authReq{method: http.MethodGet, path: "/api/settings/vulns/scan", cookie: cookie}); rec.Code != http.StatusServiceUnavailable {
			t.Errorf("get = %d, want 503", rec.Code)
		}
	})
}

func (v *vulnScanFix) getDefaults(t *testing.T, cookie string) scanDefaultsResp {
	t.Helper()
	rec := v.call(t, authReq{method: http.MethodGet, path: "/api/settings/vulns/scan", cookie: cookie})
	if rec.Code != http.StatusOK {
		t.Fatalf("get = %d %s", rec.Code, rec.Body)
	}
	var got scanDefaultsResp
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

// scanEnvResp is the answer of GET and PUT /api/env/{envId}/vulns/scan/policy. The overrides are pointers so that a
// null is told from a value, and raw keeps the JSON to check that a null is present and not left out.
type scanEnvResp struct {
	EnvID           string   `json:"envId"`
	Enabled         *bool    `json:"enabled"`
	Schedule        *string  `json:"schedule"`
	SchedulePreset  *string  `json:"schedulePreset"`
	ShareResults    *bool    `json:"shareResults"`
	MemoryBytes     *int64   `json:"memoryBytes"`
	NanoCPUs        *int64   `json:"nanoCpus"`
	MaxImageBytes   *int64   `json:"maxImageBytes"`
	BudgetSeconds   *int64   `json:"budgetSeconds"`
	NotifyMin       *float64 `json:"notifyMin"`
	BlockMin        *float64 `json:"blockMin"`
	BlockEnabled    *bool    `json:"blockEnabled"`
	OverrideAllowed *bool    `json:"overrideAllowed"`
	Version         int64    `json:"version"`
	Effective       struct {
		Enabled         bool    `json:"enabled"`
		Schedule        string  `json:"schedule"`
		SchedulePreset  string  `json:"schedulePreset"`
		ShareResults    bool    `json:"shareResults"`
		MemoryBytes     int64   `json:"memoryBytes"`
		NanoCPUs        int64   `json:"nanoCpus"`
		MaxImageBytes   int64   `json:"maxImageBytes"`
		BudgetSeconds   int64   `json:"budgetSeconds"`
		NotifyMin       float64 `json:"notifyMin"`
		BlockMin        float64 `json:"blockMin"`
		NotifyMinOrigin string  `json:"notifyMinOrigin"`
		BlockMinOrigin  string  `json:"blockMinOrigin"`

		BlockEnabled          bool   `json:"blockEnabled"`
		OverrideAllowed       bool   `json:"overrideAllowed"`
		BlockEnabledOrigin    string `json:"blockEnabledOrigin"`
		OverrideAllowedOrigin string `json:"overrideAllowedOrigin"`
		Blocking              bool   `json:"blocking"`
	} `json:"effective"`
	raw map[string]json.RawMessage
}

// scanEnvFix is a vulnerability scan fixture with one agent environment and the users who hold each role on it.
type scanEnvFix struct {
	*vulnScanFix
	envID string
	// viewer, operator and envadmin hold that role on the environment only; admin is the instance admin; stranger
	// holds no role on it.
	cookies map[string][2]string
}

func newScanEnvFix(t *testing.T) *scanEnvFix {
	t.Helper()
	a := newAgentFix(t)
	v := attachVulnScan(t, a.authFixture)
	env := a.srv.NewEnvironment(t, "Home swarm")
	for name, role := range map[string]string{"viewer": "viewer", "operator": "operator", "envadmin": "admin"} {
		v.addUser(t, name, false)
		v.addEnvRole(t, name, env.ID, role)
	}
	v.addUser(t, "stranger", false)
	f := &scanEnvFix{vulnScanFix: v, envID: env.ID, cookies: map[string][2]string{}}
	for _, name := range []string{"admin", "viewer", "operator", "envadmin", "stranger"} {
		cookie, csrf := v.signIn(t, name, false)
		f.cookies[name] = [2]string{cookie, csrf}
	}
	return f
}

func (f *scanEnvFix) path() string { return "/api/env/" + f.envID + "/vulns/scan/policy" }

func (f *scanEnvFix) get(t *testing.T, who string) (int, scanEnvResp) {
	t.Helper()
	c := f.cookies[who]
	return f.decode(t, f.call(t, authReq{method: http.MethodGet, path: f.path(), cookie: c[0]}))
}

// put saves the overrides in body, which is a JSON object, as who.
func (f *scanEnvFix) put(t *testing.T, who, body string) (int, scanEnvResp) {
	t.Helper()
	c := f.cookies[who]
	return f.decode(t, f.call(t, authReq{method: http.MethodPut, path: f.path(), cookie: c[0], csrf: c[1], body: body}))
}

func (f *scanEnvFix) decode(t *testing.T, rec *httptest.ResponseRecorder) (int, scanEnvResp) {
	t.Helper()
	var got scanEnvResp
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode %s: %v", rec.Body, err)
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got.raw); err != nil {
			t.Fatal(err)
		}
	}
	return rec.Code, got
}

// stored is the number of environment policy rows, so that a refused save is shown to have written nothing.
func (f *scanEnvFix) stored(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.st.Read.QueryRow(`SELECT COUNT(*) FROM vuln_scan_env_policy WHERE env_id = ?`, f.envID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestVulnScanEnvPolicy(t *testing.T) {
	t.Parallel()
	t.Run("an environment with no row follows every default at version 0", func(t *testing.T) {
		t.Parallel()
		f := newScanEnvFix(t)
		code, got := f.get(t, "viewer")
		if code != http.StatusOK {
			t.Fatalf("get = %d", code)
		}
		if got.Enabled != nil || got.Schedule != nil || got.SchedulePreset != nil || got.ShareResults != nil ||
			got.MemoryBytes != nil || got.NanoCPUs != nil || got.MaxImageBytes != nil || got.BudgetSeconds != nil {
			t.Errorf("overrides = %+v, want every one null", got)
		}
		for _, key := range []string{"enabled", "schedule", "schedulePreset", "shareResults", "memoryBytes", "nanoCpus", "maxImageBytes", "budgetSeconds"} {
			if string(got.raw[key]) != "null" {
				t.Errorf("%s = %s, want null present in the answer", key, got.raw[key])
			}
		}
		e := got.Effective
		if got.Version != 0 || got.EnvID != f.envID || e.Enabled || e.Schedule != "30 3 * * *" || e.SchedulePreset != "daily" || !e.ShareResults {
			t.Errorf("answer = %+v, want version 0, this environment and the defaults with sharing on", got)
		}
	})

	t.Run("an environment admin turns scanning on, audited and told to the service", func(t *testing.T) {
		t.Parallel()
		f := newScanEnvFix(t)
		code, got := f.put(t, "envadmin", `{"version":0,"enabled":true}`)
		if code != http.StatusOK || got.Enabled == nil || !*got.Enabled || !got.Effective.Enabled || got.Version != 1 {
			t.Fatalf("put = %d %+v, want 200, enabled, version 1", code, got)
		}
		rows := f.scanAudits(t, "vuln.scan_policy_changed")
		if len(rows) != 1 {
			t.Fatalf("audit rows = %+v, want one", rows)
		}
		r := rows[0]
		if r.TargetType != "environment" || r.TargetID != f.envID || r.EnvID != f.envID || r.Result != "success" {
			t.Errorf("row = %+v, want an environment row for %s", r, f.envID)
		}
		if len(r.Details) != 2 || r.Details["enabled_from"] != "default" || r.Details["enabled_to"] != "true" {
			t.Errorf("details = %v, want enabled_from default and enabled_to true only", r.Details)
		}
		if f.changed != 1 {
			t.Errorf("Changed called %d times, want once", f.changed)
		}
	})

	t.Run("a follows-again null is a change and shows as default", func(t *testing.T) {
		t.Parallel()
		f := newScanEnvFix(t)
		if code, _ := f.put(t, "envadmin", `{"version":0,"enabled":true}`); code != http.StatusOK {
			t.Fatalf("first save = %d", code)
		}
		code, got := f.put(t, "envadmin", `{"version":1,"enabled":null}`)
		if code != http.StatusOK || got.Enabled != nil || got.Effective.Enabled {
			t.Fatalf("put = %d %+v, want enabled following the default (off) again", code, got)
		}
		rows := f.scanAudits(t, "vuln.scan_policy_changed")
		if len(rows) != 2 || rows[1].Details["enabled_from"] != "true" || rows[1].Details["enabled_to"] != "default" {
			t.Fatalf("audit rows = %+v, want a second row from true to default", rows)
		}
	})

	t.Run("an environment admin sets the schedule and the limits", func(t *testing.T) {
		t.Parallel()
		f := newScanEnvFix(t)
		code, got := f.put(t, "envadmin", `{"version":0,"schedule":"0 * * * *","schedulePreset":"hourly","memoryBytes":1073741824,"budgetSeconds":600}`)
		if code != http.StatusOK || got.Effective.Schedule != "0 * * * *" || got.Effective.SchedulePreset != "hourly" ||
			got.Effective.MemoryBytes != 1<<30 || got.Effective.BudgetSeconds != 600 || got.Effective.NanoCPUs != 0 {
			t.Fatalf("put = %d %+v, want the hourly schedule and the two limits applied", code, got)
		}
		rows := f.scanAudits(t, "vuln.scan_policy_changed")
		if len(rows) != 1 {
			t.Fatalf("audit rows = %+v, want one", rows)
		}
		for k, want := range map[string]string{
			"schedule_from": "default", "schedule_to": "0 * * * *", "schedule_preset_from": "default", "schedule_preset_to": "hourly",
			"memory_bytes_from": "default", "memory_bytes_to": "1073741824", "budget_seconds_from": "default", "budget_seconds_to": "600",
		} {
			if rows[0].Details[k] != want {
				t.Errorf("details[%s] = %q, want %q (all: %v)", k, rows[0].Details[k], want, rows[0].Details)
			}
		}
	})

	t.Run("a save that changes nothing is 200 with no row, no audit and no hook", func(t *testing.T) {
		t.Parallel()
		f := newScanEnvFix(t)
		code, got := f.put(t, "envadmin", `{"version":0}`)
		if code != http.StatusOK || got.Version != 0 {
			t.Fatalf("put = %d %+v, want 200 at version 0", code, got)
		}
		if n := len(f.scanAudits(t, "vuln.scan_policy_changed")); n != 0 || f.changed != 0 || f.stored(t) != 0 {
			t.Errorf("audit rows = %d, Changed calls = %d, stored = %d, want none", n, f.changed, f.stored(t))
		}
	})

	t.Run("a field the contract does not have is refused", func(t *testing.T) {
		t.Parallel()
		f := newScanEnvFix(t)
		if code, _ := f.put(t, "envadmin", `{"version":0,"envCap":3}`); code != http.StatusUnprocessableEntity {
			t.Errorf("an unknown field = %d, want 422", code)
		}
	})
}

func TestVulnScanEnvPolicyPermissions(t *testing.T) {
	t.Parallel()
	t.Run("an operator cannot turn scanning on or change the schedule", func(t *testing.T) {
		t.Parallel()
		f := newScanEnvFix(t)
		for name, body := range map[string]string{
			"enabled":  `{"version":0,"enabled":true}`,
			"schedule": `{"version":0,"schedule":"0 4 * * *","schedulePreset":"custom"}`,
			"limits":   `{"version":0,"nanoCpus":1000000000}`,
		} {
			if code, _ := f.put(t, "operator", body); code != http.StatusForbidden {
				t.Errorf("an operator changing %s = %d, want 403", name, code)
			}
		}
		if f.stored(t) != 0 || f.changed != 0 {
			t.Errorf("stored = %d, Changed calls = %d, want nothing", f.stored(t), f.changed)
		}
	})

	t.Run("an environment admin cannot change shareResults without the global permission", func(t *testing.T) {
		t.Parallel()
		f := newScanEnvFix(t)
		rec := f.call(t, authReq{
			method: http.MethodPut, path: f.path(), cookie: f.cookies["envadmin"][0], csrf: f.cookies["envadmin"][1],
			body: `{"version":0,"shareResults":false}`,
		})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("put = %d %s, want 403", rec.Code, rec.Body)
		}
		if !strings.Contains(rec.Body.String(), "shareResults") {
			t.Errorf("body = %s, want it to name shareResults", rec.Body)
		}
		if f.stored(t) != 0 || len(f.scanAudits(t, "vuln.scan_policy_changed")) != 0 || f.changed != 0 {
			t.Errorf("stored = %d, want nothing stored, audited or told", f.stored(t))
		}
	})

	t.Run("one missing permission refuses the whole request", func(t *testing.T) {
		t.Parallel()
		f := newScanEnvFix(t)
		// The admin may turn scanning on, but not change sharing: neither is stored.
		if code, _ := f.put(t, "envadmin", `{"version":0,"enabled":true,"shareResults":false}`); code != http.StatusForbidden {
			t.Fatalf("put = %d, want 403", code)
		}
		if f.stored(t) != 0 {
			t.Errorf("stored = %d rows, want the enabled change not stored either", f.stored(t))
		}
	})

	t.Run("an instance admin turns sharing off and the audit row says results are kept", func(t *testing.T) {
		t.Parallel()
		f := newScanEnvFix(t)
		code, got := f.put(t, "admin", `{"version":0,"shareResults":false}`)
		if code != http.StatusOK || got.ShareResults == nil || *got.ShareResults || got.Effective.ShareResults {
			t.Fatalf("put = %d %+v, want sharing off", code, got)
		}
		rows := f.scanAudits(t, "vuln.scan_policy_changed")
		if len(rows) != 1 {
			t.Fatalf("audit rows = %+v, want one", rows)
		}
		d := rows[0].Details
		if d["share_results_from"] != "default" || d["share_results_to"] != "false" || d["shared_results_kept"] != "true" {
			t.Errorf("details = %v, want share_results default to false with shared_results_kept true", d)
		}
	})

	t.Run("turning sharing on does not claim results were kept", func(t *testing.T) {
		t.Parallel()
		f := newScanEnvFix(t)
		if code, _ := f.put(t, "admin", `{"version":0,"shareResults":false}`); code != http.StatusOK {
			t.Fatalf("first save = %d", code)
		}
		if code, _ := f.put(t, "admin", `{"version":1,"shareResults":true}`); code != http.StatusOK {
			t.Fatalf("second save = %d", code)
		}
		rows := f.scanAudits(t, "vuln.scan_policy_changed")
		if len(rows) != 2 {
			t.Fatalf("audit rows = %+v, want two", rows)
		}
		if _, ok := rows[1].Details["shared_results_kept"]; ok {
			t.Errorf("details = %v, want no shared_results_kept when sharing goes on", rows[1].Details)
		}
	})

	t.Run("a viewer reads but cannot change anything", func(t *testing.T) {
		t.Parallel()
		f := newScanEnvFix(t)
		if code, _ := f.get(t, "viewer"); code != http.StatusOK {
			t.Errorf("get = %d, want 200", code)
		}
		if code, _ := f.put(t, "viewer", `{"version":0,"enabled":true}`); code != http.StatusForbidden {
			t.Errorf("put = %d, want 403", code)
		}
	})
}

func TestVulnScanEnvPolicyInvisible(t *testing.T) {
	t.Parallel()
	f := newScanEnvFix(t)
	if code, _ := f.get(t, "stranger"); code != http.StatusNotFound {
		t.Errorf("get = %d, want 404 for a caller with no access", code)
	}
	if code, _ := f.put(t, "stranger", `{"version":0,"enabled":true}`); code != http.StatusNotFound {
		t.Errorf("put = %d, want 404 for a caller with no access", code)
	}
	c := f.cookies["admin"]
	if rec := f.call(t, authReq{method: http.MethodGet, path: "/api/env/no-such-env/vulns/scan/policy", cookie: c[0]}); rec.Code != http.StatusNotFound {
		t.Errorf("get of an environment that does not exist = %d, want 404", rec.Code)
	}
	if f.stored(t) != 0 || f.changed != 0 {
		t.Errorf("stored = %d, Changed calls = %d, want nothing", f.stored(t), f.changed)
	}
}

func TestVulnScanEnvPolicyValidation(t *testing.T) {
	t.Parallel()
	f := newScanEnvFix(t)
	for name, body := range map[string]string{
		"a ten minute schedule":     `{"version":0,"schedule":"*/10 * * * *","schedulePreset":"custom"}`,
		"not a schedule":            `{"version":0,"schedule":"whenever"}`,
		"a preset with no schedule": `{"version":0,"schedulePreset":"daily"}`,
		"a negative limit":          `{"version":0,"memoryBytes":-1}`,
		"a budget past a day":       `{"version":0,"budgetSeconds":86401}`,
		"a budget that overflows":   `{"version":0,"budgetSeconds":9223372036854775807}`,
	} {
		if code, _ := f.put(t, "envadmin", body); code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d, want 422", name, code)
		}
	}
	if code, _ := f.put(t, "envadmin", `{"version":4,"enabled":true}`); code != http.StatusConflict {
		t.Errorf("a stale version: %d, want 409", code)
	}
	if code, got := f.put(t, "envadmin", `{"version":0,"schedule":"0 * * * *"}`); code != http.StatusOK || got.Effective.SchedulePreset != "custom" {
		t.Errorf("a schedule at the one hour minimum: %d %+v, want 200 with the preset custom", code, got)
	}
	if code, _ := f.put(t, "envadmin", `{"version":0,"enabled":true}`); code != http.StatusConflict {
		t.Errorf("of two saves that read version 0, the second: %d, want 409", code)
	}
	if f.changed != 1 {
		t.Errorf("Changed calls = %d, want the one save that went through", f.changed)
	}
}

// IN-02: the 409 of a stale save names who saved last only to a caller who may change the policy. A Viewer, who can reach
// the route, learns that it changed and not by whom.
func TestVulnScanEnvPolicyStaleSaveNamesTheAuthorOnlyToAnEditor(t *testing.T) {
	t.Parallel()
	f := newScanEnvFix(t)
	if code, _ := f.put(t, "admin", `{"version":0,"schedule":"0 * * * *","schedulePreset":"hourly"}`); code != http.StatusOK {
		t.Fatalf("the first save = %d, want 200", code)
	}
	// The stale save repeats the stored values, so it changes no field and a Viewer is not refused for a field.
	stale := func(who string) (code int, changedBy, detail string) {
		c := f.cookies[who]
		rec := f.call(t, authReq{method: http.MethodPut, path: f.path(), cookie: c[0], csrf: c[1], body: `{"version":0,"schedule":"0 * * * *","schedulePreset":"hourly"}`})
		var p struct {
			Detail string `json:"detail"`
			Errors []struct {
				Location string `json:"location"`
				Message  string `json:"message"`
			} `json:"errors"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
			t.Fatalf("decode %s: %v", rec.Body, err)
		}
		for _, e := range p.Errors {
			if e.Location == "changedBy" {
				changedBy = e.Message
			}
		}
		return rec.Code, changedBy, p.Detail
	}
	if code, by, detail := stale("envadmin"); code != http.StatusConflict || by == "" || !strings.Contains(detail, by) {
		t.Errorf("an Env Admin's stale save = %d changedBy %q detail %q, want 409 naming the author", code, by, detail)
	}
	for _, who := range []string{"viewer", "operator"} {
		code, by, detail := stale(who)
		if code != http.StatusConflict || by != "" || !strings.Contains(detail, "someone else") {
			t.Errorf("a %s's stale save = %d changedBy %q detail %q, want 409 that names no one", who, code, by, detail)
		}
	}
}

// storedDefaultThresholds is the default thresholds in tenths as the database holds them.
func (v *vulnScanFix) storedDefaultThresholds(t *testing.T) (notify, block int) {
	t.Helper()
	if err := v.st.Read.QueryRow(`SELECT notify_min, block_min FROM vuln_scan_defaults`).Scan(&notify, &block); err != nil {
		t.Fatal(err)
	}
	return notify, block
}

func TestVulnScanDefaultsThresholds(t *testing.T) {
	t.Parallel()
	t.Run("the seeded thresholds are High and Critical", func(t *testing.T) {
		t.Parallel()
		v := attachVulnScan(t, newAuthFixture(t, config.Config{}))
		cookie, _ := v.signIn(t, "admin", false)
		if got := v.getDefaults(t, cookie); got.NotifyMin != 7 || got.BlockMin != 9 {
			t.Fatalf("thresholds = %v and %v, want 7 and 9", got.NotifyMin, got.BlockMin)
		}
	})

	t.Run("a save stores tenths and answers the score", func(t *testing.T) {
		t.Parallel()
		v := attachVulnScan(t, newAuthFixture(t, config.Config{}))
		cookie, csrf := v.signIn(t, "admin", false)
		code, got := v.putDefaults(t, cookie, csrf, scanDefaultsBody(1, map[string]any{"notifyMin": 4}))
		if code != http.StatusOK || got.NotifyMin != 4 || got.BlockMin != 9 || got.Version != 2 {
			t.Fatalf("put = %d %+v, want 200 with notifyMin 4 at version 2", code, got)
		}
		if n, b := v.storedDefaultThresholds(t); n != 40 || b != 90 {
			t.Errorf("stored = %d and %d tenths, want 40 and 90", n, b)
		}
	})

	t.Run("0.1 and 10 are accepted", func(t *testing.T) {
		t.Parallel()
		v := attachVulnScan(t, newAuthFixture(t, config.Config{}))
		cookie, csrf := v.signIn(t, "admin", false)
		code, got := v.putDefaults(t, cookie, csrf, scanDefaultsBody(1, map[string]any{"notifyMin": 0.1, "blockMin": 10}))
		if code != http.StatusOK || got.NotifyMin != 0.1 || got.BlockMin != 10 {
			t.Fatalf("put = %d %+v, want 200 with 0.1 and 10", code, got)
		}
		if n, b := v.storedDefaultThresholds(t); n != 1 || b != 100 {
			t.Errorf("stored = %d and %d tenths, want 1 and 100", n, b)
		}
	})

	t.Run("a score within 1e-6 of a tenth is that tenth", func(t *testing.T) {
		t.Parallel()
		v := attachVulnScan(t, newAuthFixture(t, config.Config{}))
		cookie, csrf := v.signIn(t, "admin", false)
		code, got := v.putDefaults(t, cookie, csrf, scanDefaultsBody(1, map[string]any{"notifyMin": 7.000000001, "blockMin": 8.9999999}))
		if code != http.StatusOK || got.NotifyMin != 7 || got.BlockMin != 9 {
			t.Fatalf("put = %d %+v, want 200 with 7 and 9", code, got)
		}
		if n, b := v.storedDefaultThresholds(t); n != 70 || b != 90 {
			t.Errorf("stored = %d and %d tenths, want 70 and 90", n, b)
		}
	})

	t.Run("a score out of range or off the tenths is 422 and stores nothing", func(t *testing.T) {
		t.Parallel()
		v := attachVulnScan(t, newAuthFixture(t, config.Config{}))
		cookie, csrf := v.signIn(t, "admin", false)
		for name, over := range map[string]map[string]any{
			"notifyMin 0":     {"notifyMin": 0},
			"notifyMin 10.1":  {"notifyMin": 10.1},
			"blockMin -1":     {"blockMin": -1},
			"blockMin 0":      {"blockMin": 0},
			"blockMin 10.1":   {"blockMin": 10.1},
			"notifyMin 7.05":  {"notifyMin": 7.05},
			"blockMin 8.95":   {"blockMin": 8.95},
			"notifyMin 0.049": {"notifyMin": 0.049},
		} {
			if code, _ := v.putDefaults(t, cookie, csrf, scanDefaultsBody(1, over)); code != http.StatusUnprocessableEntity {
				t.Errorf("%s: %d, want 422", name, code)
			}
		}
		rec := v.call(t, authReq{method: http.MethodPut, path: "/api/settings/vulns/scan", cookie: cookie, csrf: csrf, body: scanDefaultsBody(1, map[string]any{"notifyMin": 7.05})})
		if !strings.Contains(rec.Body.String(), "policy_out_of_range") {
			t.Errorf("7.05 answered %s, want the policy_out_of_range problem", rec.Body)
		}
		if got := v.getDefaults(t, cookie); got.Version != 1 || v.changed != 0 {
			t.Errorf("defaults = %+v, Changed calls = %d, want the seed untouched", got, v.changed)
		}
	})

	t.Run("leaving a threshold out is 422 and stores nothing", func(t *testing.T) {
		t.Parallel()
		v := attachVulnScan(t, newAuthFixture(t, config.Config{}))
		cookie, csrf := v.signIn(t, "admin", false)
		for _, key := range []string{"notifyMin", "blockMin"} {
			var body map[string]any
			if err := json.Unmarshal([]byte(scanDefaultsBody(1, map[string]any{"enabled": true})), &body); err != nil {
				t.Fatal(err)
			}
			delete(body, key)
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			if code, _ := v.putDefaults(t, cookie, csrf, string(b)); code != http.StatusUnprocessableEntity {
				t.Errorf("a body without %s = %d, want 422", key, code)
			}
		}
		if got := v.getDefaults(t, cookie); got.Version != 1 || got.Enabled || v.changed != 0 {
			t.Errorf("defaults = %+v, Changed calls = %d, want the seed untouched", got, v.changed)
		}
	})
}

func TestVulnScanDefaultsThresholdsAudit(t *testing.T) {
	t.Parallel()
	t.Run("a change of notifyMin alone writes only the thresholds row", func(t *testing.T) {
		t.Parallel()
		v := attachVulnScan(t, newAuthFixture(t, config.Config{}))
		cookie, csrf := v.signIn(t, "admin", false)
		if code, _ := v.putDefaults(t, cookie, csrf, scanDefaultsBody(1, map[string]any{"notifyMin": 4})); code != http.StatusOK {
			t.Fatalf("put = %d", code)
		}
		rows := v.scanAudits(t, "vuln.thresholds_changed")
		if len(rows) != 1 {
			t.Fatalf("thresholds rows = %+v, want one", rows)
		}
		r := rows[0]
		if r.TargetType != "vulnscan" || r.TargetID != "vulnscan" || r.EnvID != "" || r.Result != "success" {
			t.Errorf("row = %+v, want an instance level success row", r)
		}
		if len(r.Details) != 2 || r.Details["notify_min_from"] != "7.0" || r.Details["notify_min_to"] != "4.0" {
			t.Errorf("details = %v, want exactly notify_min_from 7.0 and notify_min_to 4.0", r.Details)
		}
		if n := len(v.scanAudits(t, "vuln.scan_defaults_changed")); n != 0 {
			t.Errorf("scan_defaults_changed rows = %d, want none for a threshold only save", n)
		}
	})

	t.Run("a change of the schedule and blockMin writes both rows", func(t *testing.T) {
		t.Parallel()
		v := attachVulnScan(t, newAuthFixture(t, config.Config{}))
		cookie, csrf := v.signIn(t, "admin", false)
		code, _ := v.putDefaults(t, cookie, csrf, scanDefaultsBody(1, map[string]any{
			"schedule": "0 * * * *", "schedulePreset": "hourly", "blockMin": 9.5,
		}))
		if code != http.StatusOK {
			t.Fatalf("put = %d", code)
		}
		scan := v.scanAudits(t, "vuln.scan_defaults_changed")
		thr := v.scanAudits(t, "vuln.thresholds_changed")
		if len(scan) != 1 || len(thr) != 1 {
			t.Fatalf("scan rows = %+v, threshold rows = %+v, want one of each", scan, thr)
		}
		if scan[0].Details["schedule_to"] != "0 * * * *" {
			t.Errorf("scan details = %v, want the schedule change", scan[0].Details)
		}
		if _, ok := scan[0].Details["block_min_to"]; ok {
			t.Errorf("scan details = %v, want no threshold keys", scan[0].Details)
		}
		if len(thr[0].Details) != 2 || thr[0].Details["block_min_from"] != "9.0" || thr[0].Details["block_min_to"] != "9.5" {
			t.Errorf("threshold details = %v, want exactly block_min_from 9.0 and block_min_to 9.5", thr[0].Details)
		}
	})

	t.Run("a save that changes no threshold writes no thresholds row", func(t *testing.T) {
		t.Parallel()
		v := attachVulnScan(t, newAuthFixture(t, config.Config{}))
		cookie, csrf := v.signIn(t, "admin", false)
		if code, _ := v.putDefaults(t, cookie, csrf, scanDefaultsBody(1, map[string]any{"enabled": true})); code != http.StatusOK {
			t.Fatalf("put = %d", code)
		}
		if n := len(v.scanAudits(t, "vuln.thresholds_changed")); n != 0 {
			t.Errorf("thresholds rows = %d, want none", n)
		}
	})
}

// putForbidden saves body as who, expects 403 and answers the detail, which names the fields that were refused.
func (f *scanEnvFix) putForbidden(t *testing.T, who, body string) string {
	t.Helper()
	c := f.cookies[who]
	rec := f.call(t, authReq{method: http.MethodPut, path: f.path(), cookie: c[0], csrf: c[1], body: body})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("put %s = %d %s, want 403", body, rec.Code, rec.Body)
	}
	var p struct {
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("decode %s: %v", rec.Body, err)
	}
	return p.Detail
}

func TestVulnScanEnvPolicyThresholds(t *testing.T) {
	t.Parallel()
	t.Run("an environment with no row shows null overrides and the defaults as global", func(t *testing.T) {
		t.Parallel()
		f := newScanEnvFix(t)
		code, got := f.get(t, "viewer")
		if code != http.StatusOK {
			t.Fatalf("get = %d", code)
		}
		for _, key := range []string{"notifyMin", "blockMin"} {
			if string(got.raw[key]) != "null" {
				t.Errorf("%s = %s, want null present in the answer", key, got.raw[key])
			}
		}
		e := got.Effective
		if e.NotifyMin != 7 || e.BlockMin != 9 || e.NotifyMinOrigin != "global" || e.BlockMinOrigin != "global" {
			t.Errorf("effective = %+v, want 7 and 9, both global", e)
		}
	})

	t.Run("an environment admin sets notifyMin and it shows with its origin", func(t *testing.T) {
		t.Parallel()
		f := newScanEnvFix(t)
		code, got := f.put(t, "envadmin", `{"version":0,"notifyMin":4}`)
		if code != http.StatusOK || got.NotifyMin == nil || *got.NotifyMin != 4 || got.BlockMin != nil {
			t.Fatalf("put = %d %+v, want 200 with notifyMin 4 and blockMin null", code, got)
		}
		if _, got := f.get(t, "viewer"); got.NotifyMin == nil || *got.NotifyMin != 4 ||
			got.Effective.NotifyMin != 4 || got.Effective.NotifyMinOrigin != "environment" ||
			got.Effective.BlockMin != 9 || got.Effective.BlockMinOrigin != "global" {
			t.Errorf("get = %+v, want effective notifyMin 4 from the environment and blockMin 9 from global", got)
		}
	})

	t.Run("null or leaving it out follows the default again", func(t *testing.T) {
		t.Parallel()
		f := newScanEnvFix(t)
		if code, _ := f.put(t, "envadmin", `{"version":0,"notifyMin":4,"blockMin":9.5}`); code != http.StatusOK {
			t.Fatalf("first save = %d", code)
		}
		code, got := f.put(t, "envadmin", `{"version":1,"notifyMin":null,"blockMin":9.5}`)
		if code != http.StatusOK || got.NotifyMin != nil || got.Effective.NotifyMin != 7 || got.Effective.NotifyMinOrigin != "global" ||
			got.BlockMin == nil || *got.BlockMin != 9.5 || got.Effective.BlockMinOrigin != "environment" {
			t.Fatalf("put = %d %+v, want notifyMin back to 7 from global and blockMin 9.5 kept", code, got)
		}
		code, got = f.put(t, "envadmin", `{"version":2}`)
		if code != http.StatusOK || got.BlockMin != nil || got.Effective.BlockMin != 9 || got.Effective.BlockMinOrigin != "global" {
			t.Fatalf("put = %d %+v, want blockMin back to 9 from global when left out", code, got)
		}
	})

	t.Run("a score out of range or off the tenths is 422 and stores nothing", func(t *testing.T) {
		t.Parallel()
		f := newScanEnvFix(t)
		for name, body := range map[string]string{
			"notifyMin 0":    `{"version":0,"notifyMin":0}`,
			"notifyMin 10.1": `{"version":0,"notifyMin":10.1}`,
			"blockMin 0":     `{"version":0,"blockMin":0}`,
			"notifyMin 7.05": `{"version":0,"notifyMin":7.05}`,
			"blockMin 8.95":  `{"version":0,"blockMin":8.95}`,
		} {
			if code, _ := f.put(t, "envadmin", body); code != http.StatusUnprocessableEntity {
				t.Errorf("%s: %d, want 422", name, code)
			}
		}
		c := f.cookies["envadmin"]
		rec := f.call(t, authReq{method: http.MethodPut, path: f.path(), cookie: c[0], csrf: c[1], body: `{"version":0,"blockMin":7.05}`})
		if !strings.Contains(rec.Body.String(), "policy_out_of_range") {
			t.Errorf("7.05 answered %s, want the policy_out_of_range problem", rec.Body)
		}
		if f.stored(t) != 0 || f.changed != 0 {
			t.Errorf("stored = %d, Changed calls = %d, want nothing", f.stored(t), f.changed)
		}
	})

	t.Run("a stale save of the thresholds is 409 and writes nothing", func(t *testing.T) {
		t.Parallel()
		f := newScanEnvFix(t)
		if code, _ := f.put(t, "envadmin", `{"version":0,"notifyMin":4}`); code != http.StatusOK {
			t.Fatalf("first save = %d", code)
		}
		if code, _ := f.put(t, "envadmin", `{"version":0,"notifyMin":5}`); code != http.StatusConflict {
			t.Errorf("a stale save = %d, want 409", code)
		}
		if _, got := f.get(t, "envadmin"); got.NotifyMin == nil || *got.NotifyMin != 4 {
			t.Errorf("notifyMin = %v, want the first save's 4", got.NotifyMin)
		}
		if n := len(f.scanAudits(t, "vuln.thresholds_changed")); n != 1 {
			t.Errorf("thresholds rows = %d, want the one of the first save", n)
		}
	})
}

func TestVulnScanEnvPolicyThresholdsPermission(t *testing.T) {
	t.Parallel()
	t.Run("an operator changing blockMin is refused naming it, and nothing is stored", func(t *testing.T) {
		t.Parallel()
		f := newScanEnvFix(t)
		detail := f.putForbidden(t, "operator", `{"version":0,"blockMin":8}`)
		if !strings.Contains(detail, "blockMin") || strings.Contains(detail, "notifyMin") {
			t.Errorf("detail = %q, want it to name blockMin only", detail)
		}
		if f.stored(t) != 0 || f.changed != 0 || len(f.scanAudits(t, "vuln.thresholds_changed")) != 0 {
			t.Errorf("stored = %d, Changed calls = %d, want nothing stored, told or audited", f.stored(t), f.changed)
		}
	})

	t.Run("a refusal names the scan fields first and then the thresholds", func(t *testing.T) {
		t.Parallel()
		f := newScanEnvFix(t)
		detail := f.putForbidden(t, "operator", `{"version":0,"blockMin":8,"notifyMin":5,"enabled":true}`)
		if !strings.Contains(detail, "enabled, notifyMin, blockMin") {
			t.Errorf("detail = %q, want the fields as \"enabled, notifyMin, blockMin\"", detail)
		}
		detail = f.putForbidden(t, "operator", `{"version":0,"enabled":true,"blockMin":8}`)
		if !strings.Contains(detail, "enabled, blockMin") {
			t.Errorf("detail = %q, want the fields as \"enabled, blockMin\"", detail)
		}
		if f.stored(t) != 0 {
			t.Errorf("stored = %d rows, want nothing", f.stored(t))
		}
	})

	t.Run("an operator sending the stored thresholds unchanged is not refused", func(t *testing.T) {
		t.Parallel()
		f := newScanEnvFix(t)
		if code, _ := f.put(t, "envadmin", `{"version":0,"notifyMin":4,"blockMin":9.5}`); code != http.StatusOK {
			t.Fatalf("admin save = %d", code)
		}
		if code, _ := f.put(t, "operator", `{"version":1,"notifyMin":4,"blockMin":9.5}`); code != http.StatusOK {
			t.Errorf("an operator repeating the stored values = %d, want 200", code)
		}
		if code, _ := f.put(t, "operator", `{"version":1,"notifyMin":4}`); code != http.StatusForbidden {
			t.Errorf("an operator dropping blockMin = %d, want 403 (that changes it)", code)
		}
	})

	t.Run("a viewer cannot change a threshold", func(t *testing.T) {
		t.Parallel()
		f := newScanEnvFix(t)
		if code, _ := f.put(t, "viewer", `{"version":0,"notifyMin":4}`); code != http.StatusForbidden {
			t.Errorf("put = %d, want 403", code)
		}
	})
}

func TestVulnScanEnvPolicyThresholdsAudit(t *testing.T) {
	t.Parallel()
	t.Run("a change of notifyMin alone writes only the thresholds row", func(t *testing.T) {
		t.Parallel()
		f := newScanEnvFix(t)
		if code, _ := f.put(t, "envadmin", `{"version":0,"notifyMin":4}`); code != http.StatusOK {
			t.Fatalf("put = %d", code)
		}
		rows := f.scanAudits(t, "vuln.thresholds_changed")
		if len(rows) != 1 {
			t.Fatalf("thresholds rows = %+v, want one", rows)
		}
		r := rows[0]
		if r.TargetType != "environment" || r.TargetID != f.envID || r.EnvID != f.envID || r.Result != "success" {
			t.Errorf("row = %+v, want an environment row for %s", r, f.envID)
		}
		if len(r.Details) != 2 || r.Details["notify_min_from"] != "default" || r.Details["notify_min_to"] != "4.0" {
			t.Errorf("details = %v, want exactly notify_min_from default and notify_min_to 4.0", r.Details)
		}
		if n := len(f.scanAudits(t, "vuln.scan_policy_changed")); n != 0 {
			t.Errorf("scan_policy_changed rows = %d, want none for a threshold only save", n)
		}
		if f.changed != 1 {
			t.Errorf("Changed called %d times, want once", f.changed)
		}
	})

	t.Run("a change of enabled and blockMin writes one row of each", func(t *testing.T) {
		t.Parallel()
		f := newScanEnvFix(t)
		if code, _ := f.put(t, "envadmin", `{"version":0,"enabled":true,"blockMin":9.5}`); code != http.StatusOK {
			t.Fatalf("put = %d", code)
		}
		scan := f.scanAudits(t, "vuln.scan_policy_changed")
		thr := f.scanAudits(t, "vuln.thresholds_changed")
		if len(scan) != 1 || len(thr) != 1 {
			t.Fatalf("scan rows = %+v, threshold rows = %+v, want one of each", scan, thr)
		}
		if len(scan[0].Details) != 2 || scan[0].Details["enabled_to"] != "true" {
			t.Errorf("scan details = %v, want only the enabled change", scan[0].Details)
		}
		if len(thr[0].Details) != 2 || thr[0].Details["block_min_from"] != "default" || thr[0].Details["block_min_to"] != "9.5" {
			t.Errorf("threshold details = %v, want exactly block_min_from default and block_min_to 9.5", thr[0].Details)
		}
	})

	t.Run("going back to the default is audited from the score to default", func(t *testing.T) {
		t.Parallel()
		f := newScanEnvFix(t)
		if code, _ := f.put(t, "envadmin", `{"version":0,"notifyMin":4}`); code != http.StatusOK {
			t.Fatalf("first save = %d", code)
		}
		if code, _ := f.put(t, "envadmin", `{"version":1}`); code != http.StatusOK {
			t.Fatalf("second save = %d", code)
		}
		rows := f.scanAudits(t, "vuln.thresholds_changed")
		if len(rows) != 2 || rows[1].Details["notify_min_from"] != "4.0" || rows[1].Details["notify_min_to"] != "default" {
			t.Fatalf("rows = %+v, want a second row from 4.0 to default", rows)
		}
	})
}

// The gate switches of an environment (Phase 35, D-01): blocking and overrides allowed, each the environment's own or
// the instance default, with where it comes from and whether blocking applies now.
func TestVulnScanEnvPolicyGateFieldsDefault(t *testing.T) {
	t.Parallel()
	f := newScanEnvFix(t)
	code, got := f.get(t, "viewer")
	if code != http.StatusOK {
		t.Fatalf("get = %d", code)
	}
	for _, key := range []string{"blockEnabled", "overrideAllowed"} {
		if string(got.raw[key]) != "null" {
			t.Errorf("%s = %s, want null present in the answer", key, got.raw[key])
		}
	}
	e := got.Effective
	if got.BlockEnabled != nil || got.OverrideAllowed != nil || e.BlockEnabled || !e.OverrideAllowed ||
		e.BlockEnabledOrigin != "global" || e.OverrideAllowedOrigin != "global" || e.Blocking {
		t.Errorf("answer = %+v, want both null, blocking off, overrides allowed, both origins global", got)
	}
}

func TestVulnScanEnvPolicyBlockEnabled(t *testing.T) {
	t.Parallel()
	f := newScanEnvFix(t)
	code, got := f.put(t, "envadmin", `{"version":0,"enabled":true,"blockEnabled":true}`)
	if code != http.StatusOK || got.BlockEnabled == nil || !*got.BlockEnabled || got.OverrideAllowed != nil {
		t.Fatalf("put = %d %+v, want 200 with blockEnabled true and overrideAllowed null", code, got)
	}
	e := got.Effective
	if !e.BlockEnabled || e.BlockEnabledOrigin != "environment" || !e.Blocking || e.OverrideAllowedOrigin != "global" {
		t.Errorf("effective = %+v, want blocking on from the environment", e)
	}
	_, read := f.get(t, "viewer")
	if read.BlockEnabled == nil || !*read.BlockEnabled || !read.Effective.Blocking || read.Effective.BlockEnabledOrigin != "environment" {
		t.Errorf("read = %+v, want the same answer as the save", read)
	}
	rows := f.scanAudits(t, "vuln.scan_policy_changed")
	if len(rows) != 1 {
		t.Fatalf("audit rows = %+v, want one", rows)
	}
	d := rows[0].Details
	if d["block_enabled_from"] != "default" || d["block_enabled_to"] != "true" || d["enabled_to"] != "true" || len(d) != 4 {
		t.Errorf("details = %v, want enabled and block_enabled, each from default to true", d)
	}
	if _, ok := d["override_allowed_to"]; ok {
		t.Errorf("details = %v, want no override_allowed key for an unchanged field", d)
	}

	// Turning overrides off is its own audited change, and the same values again change nothing.
	if code, got := f.put(t, "envadmin", `{"version":1,"enabled":true,"blockEnabled":true,"overrideAllowed":false}`); code != http.StatusOK ||
		got.Effective.OverrideAllowed || got.Effective.OverrideAllowedOrigin != "environment" {
		t.Fatalf("second put = %d %+v, want overrides off from the environment", code, got)
	}
	rows = f.scanAudits(t, "vuln.scan_policy_changed")
	if len(rows) != 2 || rows[1].Details["override_allowed_from"] != "default" || rows[1].Details["override_allowed_to"] != "false" || len(rows[1].Details) != 2 {
		t.Fatalf("audit rows = %+v, want a second row for override_allowed only", rows)
	}
	if code, got := f.put(t, "envadmin", `{"version":2,"enabled":true,"blockEnabled":true,"overrideAllowed":false}`); code != http.StatusOK || got.Version != 2 {
		t.Fatalf("repeat put = %d %+v, want 200 at version 2", code, got)
	}
	if n := len(f.scanAudits(t, "vuln.scan_policy_changed")); n != 2 {
		t.Errorf("audit rows = %d, want a save that changes nothing to write none", n)
	}
}

// problemTypeOf is the problem type of an error answer.
func problemTypeOf(body []byte) string {
	var p struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(body, &p)
	return p.Type
}

// putRefused saves body as who and returns the status and the problem type, for a save that is refused.
func (f *scanEnvFix) putRefused(t *testing.T, who, body string) (int, string) {
	t.Helper()
	c := f.cookies[who]
	rec := f.call(t, authReq{method: http.MethodPut, path: f.path(), cookie: c[0], csrf: c[1], body: body})
	return rec.Code, problemTypeOf(rec.Body.Bytes())
}

// makeLocal turns the fixture's environment into the local-socket one, which reaches Docker without an agent.
func (f *scanEnvFix) makeLocal(t *testing.T) {
	t.Helper()
	if _, err := f.st.Write.Exec(`UPDATE environments SET kind = 'local' WHERE id = ?`, f.envID); err != nil {
		t.Fatal(err)
	}
}

// D-02 and D-03: blocking is never stored on where it could not run at the time of the save.
func TestVulnScanEnvPolicyBlockingNeedsScanning(t *testing.T) {
	t.Parallel()
	f := newScanEnvFix(t)
	if code, typ := f.putRefused(t, "envadmin", `{"version":0,"blockEnabled":true}`); code != http.StatusUnprocessableEntity || typ != "blocking_needs_scanning" {
		t.Fatalf("blocking with scanning off = %d %q, want 422 blocking_needs_scanning", code, typ)
	}
	if f.stored(t) != 0 || f.changed != 0 || len(f.scanAudits(t, "vuln.scan_policy_changed")) != 0 {
		t.Errorf("stored = %d, Changed calls = %d, want nothing stored, told or audited", f.stored(t), f.changed)
	}
	// Scanning on at the instance level counts: the effective scanning after the save is what is judged.
	if code, _ := f.putDefaultsEnabled(t, true); code != http.StatusOK {
		t.Fatalf("turning the default on = %d", code)
	}
	if code, got := f.put(t, "envadmin", `{"version":0,"blockEnabled":true}`); code != http.StatusOK || !got.Effective.Blocking {
		t.Errorf("blocking with scanning on by default = %d %+v, want 200 and blocking", code, got)
	}
	// An environment that turns scanning off itself, with blocking turned on in the same save, is refused.
	g := newScanEnvFix(t)
	if code, _ := g.putDefaultsEnabled(t, true); code != http.StatusOK {
		t.Fatalf("turning the default on = %d", code)
	}
	if code, typ := g.putRefused(t, "envadmin", `{"version":0,"enabled":false,"blockEnabled":true}`); code != http.StatusUnprocessableEntity || typ != "blocking_needs_scanning" {
		t.Errorf("blocking with scanning set off in the same save = %d %q, want 422 blocking_needs_scanning", code, typ)
	}
}

// putDefaultsEnabled turns the instance default of scanning on or off as the instance admin.
func (f *scanEnvFix) putDefaultsEnabled(t *testing.T, on bool) (int, scanDefaultsResp) {
	t.Helper()
	c := f.cookies["admin"]
	var cur scanDefaultsResp
	rec := f.call(t, authReq{method: http.MethodGet, path: "/api/settings/vulns/scan", cookie: c[0]})
	if err := json.Unmarshal(rec.Body.Bytes(), &cur); err != nil {
		t.Fatalf("decode %s: %v", rec.Body, err)
	}
	return f.putDefaults(t, c[0], c[1], scanDefaultsBody(cur.Version, map[string]any{"enabled": on}))
}

func TestVulnScanEnvPolicyBlockingNeedsAgent(t *testing.T) {
	t.Parallel()
	f := newScanEnvFix(t)
	f.makeLocal(t)
	if code, typ := f.putRefused(t, "envadmin", `{"version":0,"enabled":true,"blockEnabled":true}`); code != http.StatusUnprocessableEntity || typ != "blocking_needs_agent" {
		t.Fatalf("blocking on a local environment = %d %q, want 422 blocking_needs_agent", code, typ)
	}
	if f.stored(t) != 0 || f.changed != 0 || len(f.scanAudits(t, "vuln.scan_policy_changed")) != 0 {
		t.Errorf("stored = %d, Changed calls = %d, want nothing stored, told or audited", f.stored(t), f.changed)
	}
	if code, got := f.put(t, "envadmin", `{"version":0,"overrideAllowed":false}`); code != http.StatusOK || got.OverrideAllowed == nil || *got.OverrideAllowed {
		t.Errorf("overrides on a local environment = %d %+v, want 200 with overrideAllowed false", code, got)
	}
	// Turning blocking off, or leaving it as it follows the default, is not judged.
	if code, _ := f.put(t, "envadmin", `{"version":1,"overrideAllowed":false,"blockEnabled":false}`); code != http.StatusOK {
		t.Errorf("blockEnabled false on a local environment = %d, want 200", code)
	}
}

// D-02 second half: scanning can be turned off under blocking; the stored switch stays and blocking reads false.
func TestVulnScanEnvPolicyScanningOffKeepsBlock(t *testing.T) {
	t.Parallel()
	f := newScanEnvFix(t)
	if code, got := f.put(t, "envadmin", `{"version":0,"enabled":true,"blockEnabled":true}`); code != http.StatusOK || !got.Effective.Blocking {
		t.Fatalf("setup = %d %+v, want blocking on", code, got)
	}
	code, got := f.put(t, "envadmin", `{"version":1,"enabled":false,"blockEnabled":true}`)
	if code != http.StatusOK {
		t.Fatalf("scanning off under blocking = %d, want 200", code)
	}
	if got.BlockEnabled == nil || !*got.BlockEnabled || !got.Effective.BlockEnabled || got.Effective.Enabled || got.Effective.Blocking {
		t.Errorf("answer = %+v, want blockEnabled kept on, scanning off and blocking false", got)
	}
	// Saving the same unrelated field while scanning stays off does not trip the refusal either.
	if code, _ := f.put(t, "envadmin", `{"version":2,"enabled":false,"blockEnabled":true,"overrideAllowed":false}`); code != http.StatusOK {
		t.Errorf("a save that keeps blocking under scanning off = %d, want 200", code)
	}
}

func TestVulnScanDefaultsGateFields(t *testing.T) {
	t.Parallel()
	v := attachVulnScan(t, newAuthFixture(t, config.Config{}))
	cookie, csrf := v.signIn(t, "admin", false)
	rec := v.call(t, authReq{method: http.MethodGet, path: "/api/settings/vulns/scan", cookie: cookie})
	var fresh scanDefaultsResp
	if err := json.Unmarshal(rec.Body.Bytes(), &fresh); err != nil {
		t.Fatal(err)
	}
	if fresh.BlockEnabled || !fresh.OverrideAllowed {
		t.Fatalf("fresh defaults = %+v, want blocking off and overrides allowed", fresh)
	}
	code, got := v.putDefaults(t, cookie, csrf, scanDefaultsBody(fresh.Version, map[string]any{"blockEnabled": true, "overrideAllowed": false}))
	if code != http.StatusOK || !got.BlockEnabled || got.OverrideAllowed || got.Version != fresh.Version+1 {
		t.Fatalf("put = %d %+v, want both switches saved", code, got)
	}
	rows := v.scanAudits(t, "vuln.scan_defaults_changed")
	if len(rows) != 1 {
		t.Fatalf("audit rows = %+v, want one", rows)
	}
	for k, want := range map[string]string{"block_enabled_from": "false", "block_enabled_to": "true", "override_allowed_from": "true", "override_allowed_to": "false"} {
		if rows[0].Details[k] != want {
			t.Errorf("details[%s] = %q, want %q (all: %v)", k, rows[0].Details[k], want, rows[0].Details)
		}
	}
	if len(rows[0].Details) != 4 {
		t.Errorf("details = %v, want only the two switches", rows[0].Details)
	}
	// The same values again change nothing.
	if code, got := v.putDefaults(t, cookie, csrf, scanDefaultsBody(got.Version, map[string]any{"blockEnabled": true, "overrideAllowed": false})); code != http.StatusOK || got.Version != fresh.Version+1 {
		t.Errorf("repeat put = %d %+v, want 200 at the same version", code, got)
	}
	// A body without them is refused: they are part of this full replace.
	body := scanDefaultsBody(got.Version, nil)
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatal(err)
	}
	delete(m, "blockEnabled")
	b, _ := json.Marshal(m)
	if code, _ := v.putDefaults(t, cookie, csrf, string(b)); code != http.StatusUnprocessableEntity {
		t.Errorf("a save without blockEnabled = %d, want 422", code)
	}
}

func TestVulnScanDefaultsGateFieldsNeedSettingsWrite(t *testing.T) {
	t.Parallel()
	v := attachVulnScan(t, newAuthFixture(t, config.Config{}))
	v.addUser(t, "plain", false)
	cookie, csrf := v.signIn(t, "plain", false)
	if code, _ := v.putDefaults(t, cookie, csrf, scanDefaultsBody(1, map[string]any{"blockEnabled": true})); code != http.StatusForbidden {
		t.Errorf("a caller without settings.write = %d, want 403", code)
	}
	adminCookie, _ := v.signIn(t, "admin", false)
	rec := v.call(t, authReq{method: http.MethodGet, path: "/api/settings/vulns/scan", cookie: adminCookie})
	var got scanDefaultsResp
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.BlockEnabled || got.Version != 1 {
		t.Errorf("defaults = %+v, want the refused save to have stored nothing", got)
	}
}

// T-35-24: both switches need vulns.policy, an Env Admin permission. The Operator holds neither it nor vulns.toggle, so
// the refusal names the field, in the field table's order, and stores nothing.
func TestVulnScanEnvPolicyGateFieldsNeedPolicyPermission(t *testing.T) {
	t.Parallel()
	f := newScanEnvFix(t)
	detail := f.putForbidden(t, "operator", `{"version":0,"blockEnabled":true}`)
	if !strings.Contains(detail, "blockEnabled") || strings.Contains(detail, "overrideAllowed") {
		t.Errorf("detail = %q, want it to name blockEnabled only", detail)
	}
	detail = f.putForbidden(t, "operator", `{"version":0,"overrideAllowed":false,"blockEnabled":true,"blockMin":8,"enabled":true}`)
	if !strings.Contains(detail, "enabled, blockMin, blockEnabled, overrideAllowed") {
		t.Errorf("detail = %q, want the fields as \"enabled, blockMin, blockEnabled, overrideAllowed\"", detail)
	}
	if f.stored(t) != 0 || f.changed != 0 || len(f.scanAudits(t, "vuln.scan_policy_changed")) != 0 {
		t.Errorf("stored = %d, Changed calls = %d, want nothing stored, told or audited", f.stored(t), f.changed)
	}
	if code, _ := f.put(t, "viewer", `{"version":0,"overrideAllowed":false}`); code != http.StatusForbidden {
		t.Errorf("a viewer changing overrideAllowed = %d, want 403", code)
	}
	// Sending a stored value unchanged is not a change.
	if code, _ := f.put(t, "envadmin", `{"version":0,"blockMin":8,"overrideAllowed":false}`); code != http.StatusOK {
		t.Fatalf("admin save = %d", code)
	}
	if code, _ := f.put(t, "operator", `{"version":1,"blockMin":8,"overrideAllowed":false}`); code != http.StatusOK {
		t.Errorf("an operator repeating the stored values = %d, want 200", code)
	}
}

// vulnSchedulePreviewAnswer is the answer of POST /api/env/{envId}/vulns/scan/schedule-preview.
type vulnSchedulePreviewAnswer struct {
	Valid    bool     `json:"valid"`
	Problem  string   `json:"problem"`
	NextRuns []string `json:"nextRuns"`
	Timezone string   `json:"timezone"`
}

func (f *scanEnvFix) preview(t *testing.T, who, spec string) (int, vulnSchedulePreviewAnswer) {
	t.Helper()
	b, err := json.Marshal(map[string]string{"schedule": spec})
	if err != nil {
		t.Fatal(err)
	}
	c := f.cookies[who]
	rec := f.call(t, authReq{method: http.MethodPost, path: "/api/env/" + f.envID + "/vulns/scan/schedule-preview", cookie: c[0], csrf: c[1], body: string(b)})
	var got vulnSchedulePreviewAnswer
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode %s: %v", rec.Body, err)
		}
	}
	return rec.Code, got
}

// The preview answers what a scan schedule would do before it is saved, in the zone the periodic scans run in, and
// stores nothing and starts no scan.
func TestVulnSchedulePreview(t *testing.T) {
	t.Parallel()
	f := newScanEnvFix(t)
	london, err := time.LoadLocation("Europe/London")
	if err != nil {
		t.Skipf("no tz database: %v", err)
	}
	f.vulnscan.Location = london
	f.h = f.build(t)
	cookie, csrf := f.signIn(t, "admin", false)
	f.cookies["admin"] = [2]string{cookie, csrf}

	code, got := f.preview(t, "viewer", "0 3 * * *")
	if code != http.StatusOK || !got.Valid || got.Problem != "" || got.Timezone != "Europe/London" || len(got.NextRuns) != 3 {
		t.Fatalf("preview = %d %+v, want valid with three runs in Europe/London", code, got)
	}
	want, err := schedule.NextRuns("0 3 * * *", f.envID, f.clk.now(), london, 3, vulnscan.MinInterval)
	if err != nil {
		t.Fatal(err)
	}
	for i, raw := range got.NextRuns {
		at, err := time.Parse(time.RFC3339, raw)
		if err != nil || !at.Equal(want[i]) {
			t.Errorf("run %d = %q (%v), want %v", i, raw, err, want[i])
		}
		if h := at.In(london).Hour(); h != 3 {
			t.Errorf("run %d is at %d o'clock in London, want 3 (with this environment's offset the hour is still 3)", i, h)
		}
	}

	for _, c := range []struct{ spec, problem string }{
		{"*/5 * * * *", "too_frequent"}, {"*/30 * * * *", "too_frequent"},
		{"not cron", "invalid"}, {"", "invalid"}, {"@every 2h", "invalid"}, {"0 3 * *", "invalid"},
	} {
		code, got := f.preview(t, "viewer", c.spec)
		if code != http.StatusOK {
			t.Fatalf("preview of %q = %d", c.spec, code)
		}
		if got.Valid || got.Problem != c.problem || len(got.NextRuns) != 0 || got.Timezone != "Europe/London" {
			t.Errorf("preview of %q = %+v, want not valid, %s, no runs and the zone named", c.spec, got, c.problem)
		}
	}
	if code, _ := f.preview(t, "viewer", strings.Repeat("*", 101)); code != http.StatusUnprocessableEntity {
		t.Errorf("a 101 character schedule = %d, want 422", code)
	}
	// Nothing was stored, told to the service or audited.
	if f.stored(t) != 0 || f.changed != 0 || len(f.scanAudits(t, "vuln.scan_policy_changed")) != 0 {
		t.Errorf("stored = %d, Changed calls = %d: a preview must change nothing", f.stored(t), f.changed)
	}
}

func TestVulnSchedulePreviewNeedsEnvironmentsRead(t *testing.T) {
	t.Parallel()
	f := newScanEnvFix(t)
	if code, _ := f.preview(t, "stranger", "0 3 * * *"); code != http.StatusForbidden && code != http.StatusNotFound {
		t.Errorf("a user with no role on the environment previewing = %d, want 403", code)
	}
	for _, who := range []string{"viewer", "operator", "envadmin", "admin"} {
		if code, got := f.preview(t, who, "0 3 * * *"); code != http.StatusOK || !got.Valid {
			t.Errorf("%s previewing = %d %+v, want 200 valid", who, code, got)
		}
	}
}

// With no Location the routes answer UTC, and a PUT that carries a timezone neither refuses it nor stores it.
func TestVulnScanPolicyTimezone(t *testing.T) {
	t.Parallel()
	london, err := time.LoadLocation("Europe/London")
	if err != nil {
		t.Skipf("no tz database: %v", err)
	}
	for _, c := range []struct {
		name string
		loc  *time.Location
		want string
	}{{"no location answers UTC", nil, "UTC"}, {"the scheduler's zone", london, "Europe/London"}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newScanEnvFix(t)
			f.vulnscan.Location = c.loc
			f.h = f.build(t)
			cookie, csrf := f.signIn(t, "admin", false)
			f.cookies["admin"] = [2]string{cookie, csrf}

			rec := f.call(t, authReq{method: http.MethodGet, path: "/api/settings/vulns/scan", cookie: cookie})
			var def struct {
				Timezone string `json:"timezone"`
				Version  int64  `json:"version"`
			}
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &def) != nil || def.Timezone != c.want {
				t.Fatalf("defaults = %d %s, want timezone %s", rec.Code, rec.Body, c.want)
			}
			code, env := f.get(t, "viewer")
			if code != http.StatusOK || string(env.raw["timezone"]) != `"`+c.want+`"` {
				t.Fatalf("environment policy = %d timezone %s, want %s", code, env.raw["timezone"], c.want)
			}
			// A PUT of the defaults carrying a timezone is not refused, and the zone is not stored.
			put := f.call(t, authReq{method: http.MethodPut, path: "/api/settings/vulns/scan", cookie: cookie, csrf: csrf,
				body: scanDefaultsBody(def.Version, map[string]any{"timezone": "Asia/Tokyo"})})
			var after struct {
				Timezone string `json:"timezone"`
			}
			if put.Code != http.StatusOK || json.Unmarshal(put.Body.Bytes(), &after) != nil || after.Timezone != c.want {
				t.Fatalf("put with a timezone = %d %s, want 200 and timezone %s", put.Code, put.Body, c.want)
			}
		})
	}
}
