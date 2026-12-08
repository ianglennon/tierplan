// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/envs"
)

// The findings items of the bell on GET /api/environments/warnings (Phase 33, D-16, D-16a, D-16d, D-17): derived at each
// request from the ledger's facts, shown to callers who hold images.read on an environment whose scan setting is on. The facts
// and the scan setting are fakes whose answers a test sets, and the clock is the tunnel's, so nothing here sleeps.

// findingsBellItem is one item of the route's answer with the facts a findings item carries.
type findingsBellItem struct {
	ID       string               `json:"id"`
	Severity string               `json:"severity"`
	EnvID    string               `json:"envId"`
	EnvName  string               `json:"envName"`
	Since    string               `json:"since"`
	Count    int                  `json:"count"`
	Vuln     *findingsBellVulnObj `json:"vuln"`
}

type findingsBellVulnObj struct {
	Repository      string   `json:"repository"`
	RepositoryCount int      `json:"repositoryCount"`
	NewCount        int      `json:"newCount"`
	NoFixCount      int      `json:"noFixCount"`
	WorstScore      float64  `json:"worstScore"`
	VulnIDs         []string `json:"vulnIds"`
	Critical        int      `json:"critical"`
	High            int      `json:"high"`
	Medium          int      `json:"medium"`
	Low             int      `json:"low"`
	Images          int      `json:"images"`
}

// findingsBell is the facts the bell reads: the findings of every environment and the environments whose scan setting is on.
type findingsBell struct {
	facts  map[string]envs.VulnFindingFacts
	scanOn map[string]bool
	err    error
}

func (b *findingsBell) deps() *api.VulnFindingsBellDeps {
	return &api.VulnFindingsBellDeps{
		ScanOn: func(envID string) bool { return b.scanOn[envID] },
		Facts: func(_ context.Context, _ time.Time) (map[string]envs.VulnFindingFacts, error) {
			return b.facts, b.err
		},
	}
}

// findingsBellFix is an agent fixture whose bell reads the fake for the findings facts.
func findingsBellFix(t *testing.T) (*agentFix, *findingsBell) {
	t.Helper()
	f := newAgentFix(t)
	fake := &findingsBell{facts: map[string]envs.VulnFindingFacts{}, scanOn: map[string]bool{}}
	f.envWarningsVulnFindings = fake.deps()
	f.h = f.build(t)
	return f, fake
}

// bellItems is the items of the answer of the route to a caller, whose raw body is returned as well.
func (f *agentFix) bellItems(t *testing.T, cookie, csrf string) ([]findingsBellItem, []byte) {
	t.Helper()
	rec := f.call(t, authReq{method: http.MethodGet, path: "/api/environments/warnings", cookie: cookie, csrf: csrf})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/environments/warnings = %d: %s", rec.Code, rec.Body)
	}
	var body struct {
		Items []findingsBellItem `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %s: %v", rec.Body, err)
	}
	var out []findingsBellItem
	for _, it := range body.Items {
		if it.ID == "vuln_findings_new" || it.ID == "vuln_findings_baseline" {
			out = append(out, it)
		}
	}
	return out, rec.Body.Bytes()
}

// nginxCrossing is one active identity of docker.io/library/nginx that crossed at the given time.
func nginxCrossing(at time.Time) envs.VulnFindingIdentity {
	return envs.VulnFindingIdentity{
		Repository: "docker.io/library/nginx", VulnID: "CVE-2026-0001", Pkg: "openssl", Tenths: 98, Fixable: false, LastCrossedAt: at,
	}
}

// TestEnvWarningsVulnFindingsNew is the tracer of the findings bell (D-16): one identity that crossed an hour ago gives one
// vuln_findings_new item with the repository, the counts, the worst score and the ID.
func TestEnvWarningsVulnFindingsNew(t *testing.T) {
	t.Parallel()
	f, fake := findingsBellFix(t)
	env := f.srv.NewEnvironment(t, "Home swarm")
	now := f.tclk.Now()
	crossed := now.Add(-time.Hour)
	fake.scanOn[env.ID] = true
	fake.facts[env.ID] = envs.VulnFindingFacts{New: []envs.VulnFindingIdentity{nginxCrossing(crossed)}}

	f.addUser(t, "bell-viewer", false)
	f.addEnvRole(t, "bell-viewer", env.ID, "viewer")
	cookie, csrf := f.signIn(t, "bell-viewer", false)
	got, _ := f.bellItems(t, cookie, csrf)
	if len(got) != 1 {
		t.Fatalf("items = %+v, want exactly one vuln_findings_new", got)
	}
	w := got[0]
	if w.ID != "vuln_findings_new" || w.Severity != "warning" || w.EnvID != env.ID || w.EnvName != "Home swarm" ||
		w.Since != utc(crossed) || w.Count != 1 || w.Vuln == nil {
		t.Fatalf("item = %+v, want a warning for the environment since %s with count 1", w, utc(crossed))
	}
	want := findingsBellVulnObj{
		Repository: "docker.io/library/nginx", RepositoryCount: 1, NewCount: 1, NoFixCount: 1, WorstScore: 9.8, VulnIDs: []string{"CVE-2026-0001"},
	}
	if !reflect.DeepEqual(*w.Vuln, want) {
		t.Errorf("vuln = %+v, want %+v", *w.Vuln, want)
	}
}

// TestEnvWarningsVulnFindingsOnlyForReaders pins T-33-33: a viewer of one environment sees its items only, and a user with no
// grant sees none.
func TestEnvWarningsVulnFindingsOnlyForReaders(t *testing.T) {
	t.Parallel()
	f, fake := findingsBellFix(t)
	env := f.srv.NewEnvironment(t, "Home swarm")
	other := f.srv.NewEnvironment(t, "Elsewhere")
	crossed := f.tclk.Now().Add(-time.Hour)
	for _, e := range []string{env.ID, other.ID} {
		fake.scanOn[e] = true
		fake.facts[e] = envs.VulnFindingFacts{New: []envs.VulnFindingIdentity{nginxCrossing(crossed)}}
	}

	f.addUser(t, "bell-viewer", false)
	f.addEnvRole(t, "bell-viewer", env.ID, "viewer")
	cookie, csrf := f.signIn(t, "bell-viewer", false)
	got, _ := f.bellItems(t, cookie, csrf)
	if len(got) != 1 || got[0].EnvID != env.ID {
		t.Errorf("a viewer of the environment got %+v, want only its own item", got)
	}

	f.addUser(t, "bell-nobody", false)
	cookie, csrf = f.signIn(t, "bell-nobody", false)
	if got, _ := f.bellItems(t, cookie, csrf); len(got) != 0 {
		t.Errorf("a user with no grant got %+v, want nothing", got)
	}

	// The instance admin reads both.
	got, _ = f.bellItems(t, f.cookie, f.csrf)
	ids := []string{}
	for _, it := range got {
		ids = append(ids, it.EnvID)
	}
	sort.Strings(ids)
	want := []string{env.ID, other.ID}
	sort.Strings(want)
	if !reflect.DeepEqual(ids, want) {
		t.Errorf("the admin's items are of %v, want %v", ids, want)
	}
}

// TestEnvWarningsVulnFindingsScanningOff pins D-17: an environment whose scan setting is off lists nothing, whatever the facts.
func TestEnvWarningsVulnFindingsScanningOff(t *testing.T) {
	t.Parallel()
	f, fake := findingsBellFix(t)
	env := f.srv.NewEnvironment(t, "Home swarm")
	now := f.tclk.Now()
	fake.scanOn[env.ID] = false
	fake.facts[env.ID] = envs.VulnFindingFacts{
		New:         []envs.VulnFindingIdentity{nginxCrossing(now.Add(-time.Hour))},
		BaselinedAt: now.Add(-time.Hour), Baseline: envs.VulnBaselineCounts{High: 2, Images: 3},
	}
	if got, _ := f.bellItems(t, f.cookie, f.csrf); len(got) != 0 {
		t.Errorf("scanning off: got %+v, want nothing", got)
	}
	fake.scanOn[env.ID] = true
	if got, _ := f.bellItems(t, f.cookie, f.csrf); len(got) != 2 {
		t.Errorf("scanning on: got %+v, want the new and the baseline item", got)
	}
}

// TestEnvWarningsVulnFindingsBaseline pins D-16a: a baseline closed an hour ago gives one vuln_findings_baseline item with the
// four severity counts and the images, and a baseline 7 days old gives none.
func TestEnvWarningsVulnFindingsBaseline(t *testing.T) {
	t.Parallel()
	f, fake := findingsBellFix(t)
	env := f.srv.NewEnvironment(t, "Home swarm")
	now := f.tclk.Now()
	fake.scanOn[env.ID] = true
	counts := envs.VulnBaselineCounts{Critical: 1, High: 2, Medium: 3, Low: 4, Images: 5}
	fake.facts[env.ID] = envs.VulnFindingFacts{BaselinedAt: now.Add(-time.Hour), Baseline: counts}

	got, _ := f.bellItems(t, f.cookie, f.csrf)
	if len(got) != 1 || got[0].ID != "vuln_findings_baseline" || got[0].EnvID != env.ID || got[0].Severity != "warning" || got[0].Count != 10 {
		t.Fatalf("items = %+v, want one vuln_findings_baseline with count 10", got)
	}
	v := got[0].Vuln
	if v == nil || v.Critical != 1 || v.High != 2 || v.Medium != 3 || v.Low != 4 || v.Images != 5 {
		t.Errorf("vuln = %+v, want 1, 2, 3, 4 and 5 images", v)
	}

	fake.facts[env.ID] = envs.VulnFindingFacts{BaselinedAt: now.Add(-envs.VulnFindingsWindow), Baseline: counts}
	if got, _ := f.bellItems(t, f.cookie, f.csrf); len(got) != 0 {
		t.Errorf("a baseline 7 days old: got %+v, want nothing", got)
	}
}

// TestEnvWarningsVulnFindingsWireShape pins D-11 and D-16d: an item's JSON holds only the documented keys, never a reason, a
// reason detail or an error text, and the body names no reason that an ignore carries.
func TestEnvWarningsVulnFindingsWireShape(t *testing.T) {
	t.Parallel()
	f, fake := findingsBellFix(t)
	env := f.srv.NewEnvironment(t, "Home swarm")
	now := f.tclk.Now()
	fake.scanOn[env.ID] = true
	fake.facts[env.ID] = envs.VulnFindingFacts{
		New:         []envs.VulnFindingIdentity{nginxCrossing(now.Add(-time.Hour))},
		BaselinedAt: now.Add(-time.Hour), Baseline: envs.VulnBaselineCounts{Critical: 1, High: 1, Medium: 1, Low: 1, Images: 1},
	}
	rec := f.call(t, authReq{method: http.MethodGet, path: "/api/environments/warnings", cookie: f.cookie, csrf: f.csrf})
	var body struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	allowed := map[string]map[string]bool{
		"vuln_findings_new":      set("id", "severity", "envId", "envName", "since", "count", "vuln"),
		"vuln_findings_baseline": set("id", "severity", "envId", "envName", "since", "count", "vuln"),
	}
	vulnAllowed := map[string]map[string]bool{
		"vuln_findings_new":      set("repository", "repositoryCount", "newCount", "noFixCount", "worstScore", "vulnIds"),
		"vuln_findings_baseline": set("critical", "high", "medium", "low", "images"),
	}
	seen := 0
	for _, it := range body.Items {
		var id string
		_ = json.Unmarshal(it["id"], &id)
		keys, ok := allowed[id]
		if !ok {
			continue
		}
		seen++
		for k := range it {
			if !keys[k] {
				t.Errorf("%s has the key %q, which is not documented", id, k)
			}
		}
		var vuln map[string]json.RawMessage
		if err := json.Unmarshal(it["vuln"], &vuln); err != nil {
			t.Fatalf("%s vuln: %v", id, err)
		}
		for k := range vuln {
			if !vulnAllowed[id][k] {
				t.Errorf("%s vuln has the key %q, which is not documented", id, k)
			}
		}
	}
	if seen != 2 {
		t.Fatalf("saw %d findings items, want 2", seen)
	}
}

func set(keys ...string) map[string]bool {
	m := make(map[string]bool, len(keys))
	for _, k := range keys {
		m[k] = true
	}
	return m
}

// TestEnvWarningsVulnFindingsFactsErrorIsQuiet pins that facts which cannot be read leave the findings items out and answer 200.
func TestEnvWarningsVulnFindingsFactsErrorIsQuiet(t *testing.T) {
	t.Parallel()
	f, fake := findingsBellFix(t)
	env := f.srv.NewEnvironment(t, "Home swarm")
	fake.scanOn[env.ID] = true
	fake.facts[env.ID] = envs.VulnFindingFacts{New: []envs.VulnFindingIdentity{nginxCrossing(f.tclk.Now().Add(-time.Hour))}}
	fake.err = errors.New("the ledger is unreadable")
	// bellItems fails the test on any status but 200.
	if got, _ := f.bellItems(t, f.cookie, f.csrf); len(got) != 0 {
		t.Errorf("a facts error: got %+v, want no findings item", got)
	}
}
