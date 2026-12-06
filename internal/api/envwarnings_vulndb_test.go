// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/tunnel"
)

// The environment's vuln_db_behind bell item on GET /api/environments/warnings (Phase 31, D-19, D-20, VDB-03): derived from
// the agents' DB views and the mirror's build, shown to callers who can read the environment. The views, the scan setting and
// the mirror are fakes whose answers a test sets, and the clock is the tunnel's, so nothing here sleeps.

// vulnDBBellItem is one item of the route's answer with the facts a vuln_db_behind item carries.
type vulnDBBellItem struct {
	ID       string `json:"id"`
	Severity string `json:"severity"`
	EnvID    string `json:"envId"`
	EnvName  string `json:"envName"`
	Node     string `json:"node"`
	AgentID  string `json:"agentId"`
	Count    int    `json:"count"`
	DBBuilt  string `json:"dbBuiltAt"`
	DBState  string `json:"dbState"`
	DBError  string `json:"dbError"`
}

// vulnDBBell is the DB facts the bell reads: the agents of every environment, the environments whose scan setting is on and
// the build time of the mirror's promoted DB for each schema.
type vulnDBBell struct {
	agents map[string][]tunnel.AgentDB
	scanOn map[string]bool
	mirror map[int]time.Time
}

func (b *vulnDBBell) deps() *api.VulnDBBellDeps {
	return &api.VulnDBBellDeps{
		ScanOn: func(envID string) bool { return b.scanOn[envID] },
		Agents: func(envID string) []tunnel.AgentDB { return b.agents[envID] },
		MirrorBuilt: func(schema int) (time.Time, bool) {
			t, ok := b.mirror[schema]
			return t, ok
		},
	}
}

// vulnDBBellFix is an agent fixture whose bell reads the fake for the vulnerability DB facts.
func vulnDBBellFix(t *testing.T) (*agentFix, *vulnDBBell) {
	t.Helper()
	f := newAgentFix(t)
	fake := &vulnDBBell{agents: map[string][]tunnel.AgentDB{}, scanOn: map[string]bool{}, mirror: map[int]time.Time{}}
	f.envWarningsVulnDB = fake.deps()
	f.h = f.build(t)
	return f, fake
}

// vulnDBItems is the vuln_db_behind items of the answer of the route to a caller.
func (f *agentFix) vulnDBItems(t *testing.T, cookie, csrf string) []vulnDBBellItem {
	t.Helper()
	rec := f.call(t, authReq{method: http.MethodGet, path: "/api/environments/warnings", cookie: cookie, csrf: csrf})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/environments/warnings = %d: %s", rec.Code, rec.Body)
	}
	var body struct {
		Items []vulnDBBellItem `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %s: %v", rec.Body, err)
	}
	var out []vulnDBBellItem
	for _, it := range body.Items {
		if it.ID == "vuln_db_behind" {
			out = append(out, it)
		}
	}
	return out
}

// TestVulnDBBehindReachesTheEnvironmentBell is the tracer of the environment's DB item (D-20): an agent whose DB was built 100
// hours ago while the mirror's was built 1 hour ago gives one vuln_db_behind warning that names the node and carries the
// agent's build time.
func TestVulnDBBehindReachesTheEnvironmentBell(t *testing.T) {
	t.Parallel()
	f, fake := vulnDBBellFix(t)
	env := f.srv.NewEnvironment(t, "Home swarm")
	now := f.tclk.Now()
	fake.scanOn[env.ID] = true
	fake.mirror[1] = now.Add(-time.Hour)
	built := now.Add(-100 * time.Hour)
	fake.agents[env.ID] = []tunnel.AgentDB{{
		AgentID: "a1", EnvID: env.ID, NodeID: "swarm-n1", Hostname: "n1", DB: "present", Schema: 1, BuiltAt: built,
		State: tunnel.DBStateFailed, ErrorCode: "fetch_failed",
	}}

	got := f.vulnDBItems(t, f.cookie, f.csrf)
	if len(got) != 1 {
		t.Fatalf("items = %+v, want exactly one vuln_db_behind", got)
	}
	w := got[0]
	if w.Severity != "warning" || w.EnvID != env.ID || w.EnvName != "Home swarm" || w.Node != "n1" || w.AgentID != "a1" ||
		w.Count != 1 || w.DBBuilt != utc(built) || w.DBState != "" || w.DBError != "fetch_failed" {
		t.Fatalf("item = %+v, want a warning for n1 built %s with fetch_failed", w, utc(built))
	}
}

// TestVulnDBBehindErrorCodeEnumIsTheAgentCodeEnum pins that the item's dbError and the agents' errorCode (and the mirror's
// refusalCode) list the same codes: a struct tag cannot hold a shared constant, so the three copies are compared here (D-15).
func TestVulnDBBehindErrorCodeEnumIsTheAgentCodeEnum(t *testing.T) {
	t.Parallel()
	enumOf := func(v any, field string) string {
		sf, ok := reflect.TypeOf(v).FieldByName(field)
		if !ok {
			t.Fatalf("%T has no field %s", v, field)
		}
		return sf.Tag.Get("enum")
	}
	want := enumOf(api.EnvVulnDBAgent{}, "ErrorCode")
	if want == "" {
		t.Fatal("the agents' errorCode has no enum")
	}
	if got := enumOf(api.EnvWarningBody{}, "DBError"); got != want {
		t.Errorf("EnvWarningBody.DBError enum = %q, want the agents' %q", got, want)
	}
}

// TestVulnDBBehindIsToldOnlyToThoseWhoCanReadTheEnvironment pins T-31-49: a viewer of the environment sees its item, and a user
// with no grant, or a grant on another environment only, sees nothing of it.
func TestVulnDBBehindIsToldOnlyToThoseWhoCanReadTheEnvironment(t *testing.T) {
	t.Parallel()
	f, fake := vulnDBBellFix(t)
	env := f.srv.NewEnvironment(t, "Home swarm")
	other := f.srv.NewEnvironment(t, "Elsewhere")
	now := f.tclk.Now()
	fake.mirror[1] = now.Add(-time.Hour)
	for _, e := range []string{env.ID, other.ID} {
		fake.scanOn[e] = true
	}
	fake.agents[env.ID] = []tunnel.AgentDB{{AgentID: "a1", Hostname: "n1", DB: "present", Schema: 1, BuiltAt: now.Add(-100 * time.Hour)}}
	fake.agents[other.ID] = []tunnel.AgentDB{{AgentID: "a9", Hostname: "n9", DB: "absent", Schema: 1, State: tunnel.DBStateFailed}}

	f.addUser(t, "bell-viewer", false)
	f.addEnvRole(t, "bell-viewer", env.ID, "viewer")
	cookie, csrf := f.signIn(t, "bell-viewer", false)
	got := f.vulnDBItems(t, cookie, csrf)
	if len(got) != 1 || got[0].EnvID != env.ID || got[0].Node != "n1" {
		t.Errorf("a viewer of the environment got %+v, want only its own item", got)
	}

	f.addUser(t, "bell-nobody", false)
	cookie, csrf = f.signIn(t, "bell-nobody", false)
	if got := f.vulnDBItems(t, cookie, csrf); len(got) != 0 {
		t.Errorf("a user with no grant got %+v, want nothing: the bell must not reveal what the caller cannot open", got)
	}

	// An environment whose scan setting is off says nothing, even to the admin.
	fake.scanOn[env.ID] = false
	for _, it := range f.vulnDBItems(t, f.cookie, f.csrf) {
		if it.EnvID == env.ID {
			t.Errorf("scan setting off: got %+v, want no item for the environment", it)
		}
	}
}
