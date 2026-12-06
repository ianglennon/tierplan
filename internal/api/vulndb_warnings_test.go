// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/vulndb"
)

// The vuln_db_stale item of GET /api/warnings (Phase 31, D-19, D-20, VDB-03).

// builtAgo is a promoted state row of schema whose build is age old at the fixture's clock.
func (f *ingressFix) builtAgo(schema int, age time.Duration) vulndb.State {
	built := f.clk.now().Add(-age)
	return vulndb.State{
		Schema: schema, Digest: "sha256:" + strings.Repeat("ab", 32), BuiltAt: built, FetchedAt: f.clk.now().Add(-time.Hour),
	}
}

// staleWarnings are the vuln_db_stale items among items.
func staleWarnings(items []api.WarningBody) []api.WarningBody {
	var out []api.WarningBody
	for _, it := range items {
		if it.ID == "vuln_db_stale" {
			out = append(out, it)
		}
	}
	return out
}

// D-20 tracer: a mirror build 100 hours old reaches the instance admin's bell as one warning with its schema and
// age.
func TestVulnDBStaleReachesTheAdminBell(t *testing.T) {
	t.Parallel()
	f := newIngressFix(t)
	f.scanningInUse = func() bool { return true }
	f.vulnDBStates = func(context.Context) ([]vulndb.State, error) {
		return []vulndb.State{f.builtAgo(2, 100*time.Hour)}, nil
	}

	got := staleWarnings(f.warningItems(t, f.admin))
	if len(got) != 1 || got[0].VulnDB == nil {
		t.Fatalf("got %+v, want exactly one vuln_db_stale item with a body", got)
	}
	in := got[0].VulnDB
	if in.Level != "warning" || in.Schema != 2 || in.NeverFilled {
		t.Errorf("the item is %+v, want a warning for schema 2 that is not neverFilled", in)
	}
	if in.AgeSeconds == nil || *in.AgeSeconds != 360000 {
		t.Errorf("ageSeconds is %v, want 360000 (100 h)", in.AgeSeconds)
	}
	if in.BuiltAt == nil || !in.BuiltAt.Equal(f.clk.now().Add(-100*time.Hour)) {
		t.Errorf("builtAt is %v, want the build time and not the fetch time", in.BuiltAt)
	}
}

// rawStaleItems reads GET /api/warnings as u and returns the vuln_db_stale items as raw JSON objects, so a test can
// see which keys are absent.
func (f *ingressFix) rawStaleItems(t *testing.T, u credentialUser) []map[string]any {
	t.Helper()
	rec := f.credCall(t, u, http.MethodGet, "/api/warnings", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/warnings: %d %s", rec.Code, rec.Body)
	}
	var w struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &w); err != nil {
		t.Fatalf("decode the warnings: %v", err)
	}
	var out []map[string]any
	for _, it := range w.Items {
		if it["id"] == "vuln_db_stale" {
			out = append(out, it)
		}
	}
	return out
}

// Edge VDB-03 adjacency: the thresholds are inclusive, and the age is the build's, not the fetch's.
func TestVulnDBStaleThresholdsAreInclusive(t *testing.T) {
	t.Parallel()
	f := newIngressFix(t)
	f.scanningInUse = func() bool { return true }
	for _, tc := range []struct {
		name  string
		age   time.Duration
		level string // "" means no item
	}{
		{"a second under 72 h raises nothing", 72*time.Hour - time.Second, ""},
		{"exactly 72 h is a warning", 72 * time.Hour, "warning"},
		{"a second under 168 h is a warning", 168*time.Hour - time.Second, "warning"},
		{"exactly 168 h is an error", 168 * time.Hour, "error"},
		{"a fresh build raises nothing", time.Hour, ""},
	} {
		f.vulnDBStates = func(context.Context) ([]vulndb.State, error) {
			return []vulndb.State{f.builtAgo(2, tc.age)}, nil
		}
		got := staleWarnings(f.warningItems(t, f.admin))
		switch {
		case tc.level == "" && len(got) != 0:
			t.Errorf("%s: got %+v, want no item", tc.name, got[0].VulnDB)
		case tc.level != "" && (len(got) != 1 || got[0].VulnDB == nil || got[0].VulnDB.Level != tc.level):
			t.Errorf("%s: got %+v, want one %s item", tc.name, got, tc.level)
		case tc.level != "" && (got[0].VulnDB.AgeSeconds == nil || *got[0].VulnDB.AgeSeconds != int64(tc.age/time.Second)):
			t.Errorf("%s: ageSeconds is %v, want %d", tc.name, got[0].VulnDB.AgeSeconds, int64(tc.age/time.Second))
		}
	}
}

// Edge VDB-03 empty: a mirror that was never filled says so with no build time and no age, never an age of zero,
// and says nothing while scanning is not in use.
func TestVulnDBStaleNeverFilledHasNoAge(t *testing.T) {
	t.Parallel()
	f := newIngressFix(t)
	f.vulnDBStates = func(context.Context) ([]vulndb.State, error) { return nil, nil }

	f.scanningInUse = func() bool { return true }
	got := f.rawStaleItems(t, f.admin)
	if len(got) != 1 {
		t.Fatalf("got %d vuln_db_stale items for an empty mirror while scanning, want one", len(got))
	}
	body, ok := got[0]["vulnDb"].(map[string]any)
	if !ok {
		t.Fatalf("the item has no vulnDb body: %v", got[0])
	}
	if body["neverFilled"] != true || body["level"] != "warning" || body["schema"] != float64(vulndb.DefaultSchema) {
		t.Errorf("the item body is %v, want a neverFilled warning for the default schema", body)
	}
	for _, k := range []string{"builtAt", "ageSeconds"} {
		if _, has := body[k]; has {
			t.Errorf("a never-filled item carries %q: %v", k, body)
		}
	}

	// A row that exists but holds no promoted build is the same, and names the last error.
	f.vulnDBStates = func(context.Context) ([]vulndb.State, error) {
		return []vulndb.State{{Schema: vulndb.DefaultSchema, LastErrorCode: "fetch_failed"}}, nil
	}
	typed := staleWarnings(f.warningItems(t, f.admin))
	if len(typed) != 1 || typed[0].VulnDB == nil || !typed[0].VulnDB.NeverFilled || typed[0].VulnDB.LastErrorCode != "fetch_failed" ||
		typed[0].VulnDB.BuiltAt != nil || typed[0].VulnDB.AgeSeconds != nil {
		t.Errorf("an unfilled row gave %+v, want neverFilled naming fetch_failed with no build time", typed)
	}

	f.scanningInUse = func() bool { return false }
	if got := f.rawStaleItems(t, f.admin); len(got) != 0 {
		t.Errorf("a never-filled mirror raised an item while scanning is not in use: %v", got)
	}
}

// D-20: one item per schema, only for a schema that is old, and it names that schema's last error.
func TestVulnDBStaleIsOneItemPerStaleSchema(t *testing.T) {
	t.Parallel()
	f := newIngressFix(t)
	f.scanningInUse = func() bool { return true }
	stale := f.builtAgo(3, 80*time.Hour)
	stale.LastErrorCode = "fetch_failed"
	f.vulnDBStates = func(context.Context) ([]vulndb.State, error) {
		return []vulndb.State{f.builtAgo(2, time.Hour), stale}, nil
	}

	got := staleWarnings(f.warningItems(t, f.admin))
	if len(got) != 1 || got[0].VulnDB == nil {
		t.Fatalf("got %+v, want exactly one item for the stale schema", got)
	}
	if in := got[0].VulnDB; in.Schema != 3 || in.LastErrorCode != "fetch_failed" {
		t.Errorf("the item is %+v, want schema 3 naming fetch_failed", in)
	}

	// Two stale schemas give two items, in schema order.
	f.vulnDBStates = func(context.Context) ([]vulndb.State, error) {
		return []vulndb.State{f.builtAgo(3, 200*time.Hour), f.builtAgo(2, 80*time.Hour)}, nil
	}
	got = staleWarnings(f.warningItems(t, f.admin))
	if len(got) != 2 || got[0].VulnDB.Schema != 2 || got[0].VulnDB.Level != "warning" || got[1].VulnDB.Schema != 3 || got[1].VulnDB.Level != "error" {
		t.Errorf("got %+v, want schema 2 warning then schema 3 error", got)
	}
}

// T-31-48: only the instance admin is told; a viewer and an environment's admin are not.
func TestVulnDBStaleIsForInstanceAdminsOnly(t *testing.T) {
	t.Parallel()
	f := newIngressFix(t)
	f.scanningInUse = func() bool { return true }
	viewer := f.asRoleOn(t, "stale-viewer", f.envA, "viewer")
	f.vulnDBStates = func(context.Context) ([]vulndb.State, error) {
		return []vulndb.State{f.builtAgo(2, 200*time.Hour)}, nil
	}

	if got := staleWarnings(f.warningItems(t, f.admin)); len(got) != 1 {
		t.Fatalf("the instance admin got %d items, want one", len(got))
	}
	for name, u := range map[string]credentialUser{"viewer": viewer, "environment admin": f.adminA} {
		rec := f.credCall(t, u, http.MethodGet, "/api/warnings", "")
		if strings.Contains(rec.Body.String(), "vuln_db_stale") || strings.Contains(rec.Body.String(), "vulnDb") {
			t.Errorf("a %s was told of the vulnerability DB: %d %s", name, rec.Code, rec.Body)
		}
	}
}

// The bell never fails for the mirror: a state read that errors lists nothing and the rest of the bell answers.
func TestVulnDBStaleReadErrorListsNothing(t *testing.T) {
	t.Parallel()
	f := newIngressFix(t)
	f.vulnDBStates = func(context.Context) ([]vulndb.State, error) { return nil, errors.New("database is locked") }
	f.scanningInUse = func() bool { return true }

	rec := f.credCall(t, f.admin, http.MethodGet, "/api/warnings", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/warnings with a failing state read: %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "vuln_db_stale") {
		t.Errorf("an item was listed although the state could not be read: %s", rec.Body)
	}
}

// An idle mirror ages by design: the scheduler runs no round while scanning is not in use (D-13), so an aged DB says
// nothing then, and the item comes back once scanning is on (A-WR-04).
func TestVulnDBStaleAgedDBIsGatedOnScanningInUse(t *testing.T) {
	t.Parallel()
	f := newIngressFix(t)
	f.vulnDBStates = func(context.Context) ([]vulndb.State, error) {
		return []vulndb.State{f.builtAgo(2, 100*time.Hour), f.builtAgo(3, 200*time.Hour)}, nil
	}

	// Not wired at all (a nil predicate means not in use) and wired to false: both say nothing.
	if got := staleWarnings(f.warningItems(t, f.admin)); len(got) != 0 {
		t.Errorf("with no scanning predicate, got %d items, want none", len(got))
	}
	f.scanningInUse = func() bool { return false }
	if got := staleWarnings(f.warningItems(t, f.admin)); len(got) != 0 {
		t.Errorf("with scanning not in use, got %d items for aged DBs, want none", len(got))
	}

	f.scanningInUse = func() bool { return true }
	got := staleWarnings(f.warningItems(t, f.admin))
	if len(got) != 2 || got[0].VulnDB.Level != "warning" || got[1].VulnDB.Level != "error" {
		t.Errorf("with scanning in use, got %+v, want a warning for schema 2 and an error for schema 3", got)
	}
}
