// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/config"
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
	Enabled            bool   `json:"enabled"`
	Schedule           string `json:"schedule"`
	SchedulePreset     string `json:"schedulePreset"`
	MemoryBytes        int64  `json:"memoryBytes"`
	NanoCPUs           int64  `json:"nanoCpus"`
	MaxImageBytes      int64  `json:"maxImageBytes"`
	BudgetSeconds      int64  `json:"budgetSeconds"`
	EnvCap             int    `json:"envCap"`
	GlobalCap          int    `json:"globalCap"`
	RematchConcurrency int    `json:"rematchConcurrency"`
	Version            int64  `json:"version"`
}

// scanDefaultsBody is the seeded defaults with the fields of over replaced, as a save body at version.
func scanDefaultsBody(version int64, over map[string]any) string {
	body := map[string]any{
		"enabled": false, "schedule": "30 3 * * *", "schedulePreset": "daily", "memoryBytes": 0, "nanoCpus": 0,
		"maxImageBytes": 0, "budgetSeconds": 0, "envCap": 2, "globalCap": 4, "rematchConcurrency": 2, "version": version,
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
		want := scanDefaultsResp{Schedule: "30 3 * * *", SchedulePreset: "daily", EnvCap: 2, GlobalCap: 4, RematchConcurrency: 2, Version: 1}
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
