// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/pflag"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/server"
	"github.com/ianglennon/tierplan/internal/server/servertest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The two environments every archetype is measured against. Real UUIDs, so a
// route that validates the path parameter does not reject them before the policy
// has spoken.
const (
	envA = "01980000-0000-7000-8000-00000000000a"
	envB = "01980000-0000-7000-8000-00000000000b"
	// missing never exists.
	envMissing = "01980000-0000-7000-8000-0000000000ff"
	// requestOrigin is the origin httptest gives a request and the one the Origin
	// guard expects before a public URL is stored.
	requestOrigin = "http://example.com"
)

type enforcement struct {
	t   *testing.T
	srv *server.Server
	h   http.Handler
	ids map[servertest.Archetype]string
	// seq gives every request an address of its own. The server throttles the
	// audit rows of anonymous refusals per client address (WR-04), so a harness
	// that sent hundreds of them from one address would see later refusals folded
	// into a summary row instead of one row each.
	seq int
	// writesOn is whether write tokens are switched on: false when the server was
	// built with TIERPLAN_API_TOKEN_WRITES=off (D-15). The token expectation reads
	// it.
	writesOn bool
}

func newEnforcement(t *testing.T) *enforcement {
	t.Helper()
	return newEnforcementEnv(t, nil)
}

// newEnforcementEnv builds the server newEnforcement does with extra environment
// variables, so the matrix can run a second time with write tokens off.
func newEnforcementEnv(t *testing.T, extra map[string]string) *enforcement {
	t.Helper()
	fl := pflag.NewFlagSet("enforcement", pflag.ContinueOnError)
	config.BindFlags(fl)
	env := map[string]string{"TIERPLAN_DATA_DIR": t.TempDir() + "/data"}
	maps.Copy(env, extra)
	cfg, err := config.Load(fl, func(k string) string { return env[k] }, os.ReadFile)
	if err != nil {
		t.Fatal(err)
	}
	// The test-only token wrap reads servertest.TokenScopeHeader. A request without
	// the header is unchanged, so the archetype matrix keeps its expectations (D-16).
	srv, err := server.Build(context.Background(), cfg, slog.New(slog.DiscardHandler),
		server.WithAuthenticatorWrap(servertest.WrapTokenAuth))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return &enforcement{
		t: t, srv: srv, h: srv.Handler(),
		ids:      servertest.SeedArchetypes(t, srv.Store(), envA, envB),
		writesOn: env[config.EnvAPITokenWrites] != "off",
	}
}

// send calls the handler as the archetype. Every call opens a session of its own
// and puts environments A and B back as they were, so what one call does cannot
// change what the next is expected to see. A request that is expected to be
// allowed may hold a connection open (the environments stream): the request is
// ended by its first flush, which is the handler having answered, so no timer
// decides how long a stream is given. A refusal is immediate.
func (e *enforcement) send(a servertest.Archetype, method, path string) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.sendAs(a, nil, method, path)
}

// sendAs is send with a token scope: a non-nil scope rides on the archetype's
// session in servertest.TokenScopeHeader, so the principal carries the scope as a
// token's would (Phase 40 brings the real bearer). A nil scope is send exactly.
func (e *enforcement) sendAs(a servertest.Archetype, scope *rbac.TokenScope, method, path string) *httptest.ResponseRecorder {
	e.t.Helper()
	servertest.EnsureEnvironments(e.t, e.srv.Store(), envA, envB)
	servertest.EnsureGrants(e.t, e.srv.Store(), envA, envB)
	ctx, cancel := context.WithCancel(testsupport.Context(e.t))
	defer cancel()

	body := ""
	if method != http.MethodGet && method != http.MethodDelete {
		body = "{}"
	}
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "enforcement-test")
	e.seq++
	req.RemoteAddr = fmt.Sprintf("[2001:db8:%x::1]:40000", e.seq)
	if method != http.MethodGet {
		req.Header.Set("Origin", requestOrigin)
	}
	if id := e.ids[a]; id != "" {
		cookie, csrf := servertest.SessionFor(e.t, e.srv, id)
		req.AddCookie(cookie)
		req.Header.Set("X-CSRF-Token", csrf)
	}
	if scope != nil {
		req.Header.Set(servertest.TokenScopeHeader, servertest.TokenScopeValue(*scope))
	}
	rec := &flushEnds{ResponseRecorder: httptest.NewRecorder(), end: cancel}
	e.h.ServeHTTP(rec, req)
	return rec.ResponseRecorder
}

// flushEnds ends the request it answers at the first flush. A stream handler
// flushes once it has written its opening frame, and then waits for its request
// to end; every other handler returns without flushing.
type flushEnds struct {
	*httptest.ResponseRecorder
	end context.CancelFunc
}

func (f *flushEnds) Flush() {
	f.ResponseRecorder.Flush()
	f.end()
}

type denial struct {
	count             int
	target, reason    string
	envID, actorID    string
	actorType, result string
}

func (e *enforcement) denials() denial {
	e.t.Helper()
	st := e.srv.Store()
	var d denial
	if err := st.Read.QueryRow(`SELECT count(*) FROM audit_log WHERE action = ?`, audit.ActionPermissionDenied).Scan(&d.count); err != nil {
		e.t.Fatal(err)
	}
	if d.count == 0 {
		return d
	}
	var env *string
	if err := st.Read.QueryRow(`SELECT target_id, reason, env_id, actor_id, actor_type, result FROM audit_log
WHERE action = ? ORDER BY seq DESC LIMIT 1`, audit.ActionPermissionDenied).
		Scan(&d.target, &d.reason, &env, &d.actorID, &d.actorType, &d.result); err != nil {
		e.t.Fatal(err)
	}
	if env != nil {
		d.envID = *env
	}
	return d
}

// kind is the shape of a route's requirement the harness knows how to judge.
type kind int

const (
	kindUnknown kind = iota
	kindSkip         // Public or Exempt: outside the policy
	kindSelf
	kindGlobal
	kindEnv
	// kindAudit is a SelfService route whose handler works out the caller's
	// scope: the audit log (D-09). It is open to an instance admin and to anyone
	// who holds environments.audit on at least one environment, and refuses the
	// rest with reason no_audit_scope.
	kindAudit
	// kindSelfEnv is a SelfService route that names an environment in its path and
	// answers the D-08 404 itself, because the policy gate only judges routes that
	// declare a permission: recording a use of an environment
	// (PUT /api/me/recent-environments/{envId}). It must refuse and audit an
	// environment the caller has no grant on exactly as an /api/env route does
	// (T-03-19), and be open to anyone who may read it.
	kindSelfEnv
	// kindEnvInstance is an environment route whose operation adds the
	// instance-admin gate after the policy (httpx.Router.InstanceAdminGate):
	// TierPlan's own route, which an environment's Admin may not switch because it
	// changes what the whole install trusts (D-17). Whoever the policy lets through
	// and is not an instance admin is refused 403 with reason
	// instance_admin_required.
	kindEnvInstance
)

// instanceAdminRoutes are the routes of kindEnvInstance, by method and pattern.
var instanceAdminRoutes = map[string]bool{
	"POST /api/env/{envId}/ingress/self/preview":     true,
	"POST /api/env/{envId}/ingress/self":             true,
	"POST /api/env/{envId}/ingress/self/off/preview": true,
	"DELETE /api/env/{envId}/ingress/self":           true,
}

func classify(rec httpx.RouteRecord) (kind, rbac.Permission) {
	switch {
	case rec.Exempt || rec.Req.Public:
		return kindSkip, rbac.Permission{}
	case rec.Req.SelfService && rec.Req.Perm == "" && strings.HasPrefix(rec.Path, "/api/audit"):
		reg, _ := rbac.Lookup(rbac.PermEnvironmentsAudit)
		return kindAudit, reg
	case rec.Req.SelfService && rec.Req.Perm == "" && strings.Contains(rec.Path, "{envId}"):
		return kindSelfEnv, rbac.Permission{MinRole: rbac.RoleViewer}
	case rec.Req.SelfService && rec.Req.Perm == "":
		return kindSelf, rbac.Permission{}
	}
	reg, ok := rbac.Lookup(rec.Req.Perm)
	if !ok || reg.Scope != rec.Req.Scope {
		return kindUnknown, rbac.Permission{}
	}
	// The environment's own resource, PATCH /api/env/{envId}, is in the tree too.
	envTree := rec.Path == "/api/env/{envId}" || strings.HasPrefix(rec.Path, "/api/env/{envId}/")
	switch {
	case reg.Scope == rbac.ScopeGlobal && !envTree:
		return kindGlobal, reg
	case reg.Scope == rbac.ScopeEnvironment && envTree && instanceAdminRoutes[rec.Method+" "+rec.Path]:
		return kindEnvInstance, reg
	case reg.Scope == rbac.ScopeEnvironment && envTree:
		return kindEnv, reg
	}
	return kindUnknown, rbac.Permission{}
}

type outcome int

const (
	allowed      outcome = iota // reaches the handler
	unauthorized                // 401
	forbidden                   // 403
	notVisible                  // 404 environment_not_found
)

func (o outcome) String() string {
	return [...]string{"allowed", "401", "403", "404 environment_not_found"}[o]
}

// expect says what a route must answer an archetype on one environment. It
// applies the matrix from the archetype's grant table, written out here
// independently of the Checker it is testing.
func expect(a servertest.Archetype, k kind, reg rbac.Permission, envID string) outcome {
	return expectFor(servertest.GrantsOf(a), k, reg, envID)
}

// expectFor is expect for a grant table: an archetype's own, or the narrowed one
// tokenGrants writes for a token scope.
func expectFor(g servertest.Grants, k kind, reg rbac.Permission, envID string) outcome {
	if g.Anonymous || g.Disabled {
		return unauthorized
	}
	switch k {
	case kindSelf:
		return allowed
	case kindAudit:
		// Written out from the grant table, not from the Checker: the audit log
		// opens for an instance admin and for a holder of environments.audit on
		// any environment, which is Admin on A, on B or on all of them.
		if g.InstanceAdmin || max(g.OnA, g.OnB, g.OnAll) >= reg.MinRole {
			return allowed
		}
		return forbidden
	case kindGlobal:
		if g.InstanceAdmin {
			return allowed
		}
		return forbidden
	case kindEnvInstance:
		if o := expectFor(g, kindEnv, reg, envID); o != allowed || g.InstanceAdmin {
			return o
		}
		return forbidden
	}
	if g.InstanceAdmin {
		return allowed
	}
	role := g.OnAll
	switch envID {
	case envA:
		role = max(role, g.OnA)
	case envB:
		role = max(role, g.OnB)
	}
	if role == rbac.RoleNone {
		return notVisible
	}
	if role < reg.MinRole {
		return forbidden
	}
	// An extra is an Admin's always, an Operator's only when the assignment
	// carries it, and a Viewer's never.
	holdsExtra := role == rbac.RoleAdmin || (role == rbac.RoleOperator && slices.Contains(g.Extras, reg.Name))
	if reg.Extra && !holdsExtra {
		return forbidden
	}
	return allowed
}

var pathParam = regexp.MustCompile(`\{[^}]+\}`)

// fill turns a route pattern into a request path: {envId} is the environment
// under test, every other parameter is "x".
func fill(pattern, envID string) string {
	return pathParam.ReplaceAllStringFunc(pattern, func(p string) string {
		if p == "{envId}" {
			return envID
		}
		return "x"
	})
}

func problemTypeOf(body []byte) string {
	var p struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(body, &p)
	return p.Type
}

func TestEveryRouteRefusesEveryArchetypeThatLacksItsRequirement(t *testing.T) {
	start := time.Now()
	e := newEnforcement(t)

	var judged = map[kind]int{}
	for _, rec := range e.srv.Routes() {
		k, reg := classify(rec)
		switch k {
		case kindSkip:
			continue
		case kindUnknown:
			t.Errorf("%s %s: the enforcement harness does not recognise its requirement %+v; add an expectation for it", rec.Method, rec.Path, rec.Req)
			continue
		}
		judged[k]++
		envs := []string{envA}
		if k == kindEnv || k == kindSelfEnv || k == kindEnvInstance {
			envs = []string{envA, envB}
		}
		t.Run(rec.Method+" "+rec.Path, func(t *testing.T) {
			for _, envID := range envs {
				path := fill(rec.Path, envID)
				for _, a := range servertest.Archetypes() {
					want := expect(a, k, reg, envID)
					before := e.denials()
					rr := e.send(a, rec.Method, path)
					after := e.denials()
					who := string(a) + " on " + envID + " " + rec.Method + " " + path

					if want == allowed {
						// Reaching the handler is all the policy promises; what the handler
						// then says (400, 404 for an ID of "x", 409 for an offline agent)
						// is its own business, but never a refusal by the policy.
						if rr.Code == http.StatusUnauthorized || rr.Code == http.StatusForbidden ||
							((k == kindEnv || k == kindEnvInstance) && rr.Code == http.StatusNotFound && problemTypeOf(rr.Body.Bytes()) == "environment_not_found") {
							t.Errorf("%s: %d %s, but the archetype holds the requirement", who, rr.Code, rr.Body)
						}
						if after.count != before.count {
							t.Errorf("%s: an allowed request wrote %d permission.denied rows", who, after.count-before.count)
						}
						continue
					}

					wantCode := map[outcome]int{unauthorized: http.StatusUnauthorized, forbidden: http.StatusForbidden, notVisible: http.StatusNotFound}[want]
					if rr.Code == http.StatusUnprocessableEntity || rr.Code >= http.StatusInternalServerError {
						t.Errorf("%s: a refusal answered %d, never 422 or 5xx: %s", who, rr.Code, rr.Body)
						continue
					}
					if rr.Code != wantCode {
						t.Errorf("%s: %d %s, want %s", who, rr.Code, rr.Body, want)
						continue
					}
					if want == notVisible && problemTypeOf(rr.Body.Bytes()) != "environment_not_found" {
						t.Errorf("%s: type %q, want environment_not_found", who, problemTypeOf(rr.Body.Bytes()))
					}
					if after.count != before.count+1 {
						t.Errorf("%s: permission.denied rows went from %d to %d, want one more", who, before.count, after.count)
						continue
					}
					if after.target != rec.Method+" "+rec.Path || after.result != "denied" {
						t.Errorf("%s: audit row target %q result %q, want %q denied", who, after.target, after.result, rec.Method+" "+rec.Path)
					}
					wantReason := map[outcome]string{unauthorized: "unauthenticated", forbidden: "forbidden", notVisible: "environment_not_visible"}[want]
					if k == kindAudit && want == forbidden {
						wantReason = "no_audit_scope"
					}
					if k == kindEnvInstance && want == forbidden && expect(a, kindEnv, reg, envID) == allowed {
						wantReason = "instance_admin_required"
					}
					if after.reason != wantReason {
						t.Errorf("%s: audit reason %q, want %q", who, after.reason, wantReason)
					}
					if (k == kindEnv || k == kindEnvInstance || (k == kindSelfEnv && want == notVisible)) && after.envID != envID {
						t.Errorf("%s: audit env_id %q, want the path value", who, after.envID)
					}
				}
			}
		})
	}

	// The walk must have found each shape, or it proved nothing.
	for _, k := range []kind{kindSelf, kindGlobal, kindEnv, kindAudit, kindSelfEnv, kindEnvInstance} {
		if judged[k] == 0 {
			t.Errorf("no route of kind %d was judged: the harness did not reach the registered routes", k)
		}
	}
	t.Logf("archetype driver: %d archetypes over the routes in %s", len(servertest.Archetypes()), time.Since(start))
}

// An environment a caller has no grant on answers exactly as one that does not
// exist, on a real route of the assembled server, byte for byte (D-08).
func TestAnUnseenEnvironmentAnswersExactlyLikeAMissingOne(t *testing.T) {
	e := newEnforcement(t)
	for _, a := range []servertest.Archetype{servertest.ArchetypeNoGrant, servertest.ArchetypeViewerB, servertest.ArchetypeEnvAdminA} {
		unseen := envA
		if a == servertest.ArchetypeEnvAdminA {
			unseen = envB
		}
		got := e.send(a, http.MethodGet, "/api/env/"+unseen+"/summary")
		missing := e.send(a, http.MethodGet, "/api/env/"+envMissing+"/summary")
		if got.Code != http.StatusNotFound || got.Code != missing.Code || got.Body.String() != missing.Body.String() {
			t.Errorf("%s: an environment with no grant answers %d %s, a missing one %d %s; they must be identical",
				a, got.Code, got.Body, missing.Code, missing.Body)
		}
	}
	// A disabled environment looks the same to someone who cannot see it.
	if _, err := e.srv.Store().Write.Exec(`UPDATE environments SET enabled = 0 WHERE id = ?`, envB); err != nil {
		t.Fatal(err)
	}
	rr := e.srvNoEnsureGet(servertest.ArchetypeNoGrant, "/api/env/"+envB+"/summary")
	if rr.Code != http.StatusNotFound || problemTypeOf(rr.Body.Bytes()) != "environment_not_found" {
		t.Errorf("a disabled environment, asked by a caller with no grant: %d %s, want 404 environment_not_found", rr.Code, rr.Body)
	}
	// Someone who can see it is told it is disabled.
	rr = e.srvNoEnsureGet(servertest.ArchetypeViewerB, "/api/env/"+envB+"/summary")
	if rr.Code != http.StatusConflict || problemTypeOf(rr.Body.Bytes()) != "environment_disabled" {
		t.Errorf("a disabled environment, asked by its Viewer: %d %s, want 409 environment_disabled", rr.Code, rr.Body)
	}
}

// srvNoEnsureGet is send without putting the environments back first.
func (e *enforcement) srvNoEnsureGet(a servertest.Archetype, path string) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, path, nil)
	cookie, _ := servertest.SessionFor(e.t, e.srv, e.ids[a])
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func TestEnvironmentListsShowOnlyWhatEachArchetypeCanSee(t *testing.T) {
	e := newEnforcement(t)
	// Every account has used both environments, so the recent list can only be
	// narrowed by what the account may read.
	for _, a := range servertest.Archetypes() {
		if e.ids[a] == "" {
			continue
		}
		for i, env := range []string{envA, envB} {
			if _, err := e.srv.Store().Write.Exec(`INSERT INTO user_recent_environments (user_id, env_id, used_at) VALUES (?, ?, ?)`,
				e.ids[a], env, i+1); err != nil {
				t.Fatal(err)
			}
		}
	}

	want := map[servertest.Archetype][]string{
		servertest.ArchetypeInstanceAdmin: {envA, envB},
		servertest.ArchetypeViewerAll:     {envA, envB},
		servertest.ArchetypeEnvAdminA:     {envA},
		servertest.ArchetypeOperatorA:     {envA},
		servertest.ArchetypeOperatorAExec: {envA},
		servertest.ArchetypeViewerA:       {envA},
		servertest.ArchetypeViewerB:       {envB},
		servertest.ArchetypeNoGrant:       {},
	}
	for a, ids := range want {
		t.Run(string(a), func(t *testing.T) {
			rr := e.send(a, http.MethodGet, "/api/environments")
			if rr.Code != http.StatusOK {
				t.Fatalf("GET /api/environments = %d %s", rr.Code, rr.Body)
			}
			var list struct {
				Items []struct {
					ID string `json:"id"`
				} `json:"items"`
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
				t.Fatal(err)
			}
			got := make([]string, 0, len(list.Items))
			for _, it := range list.Items {
				got = append(got, it.ID)
			}
			slices.Sort(got)
			if !slices.Equal(got, ids) {
				t.Errorf("environments = %v, want %v", got, ids)
			}

			rr = e.send(a, http.MethodGet, "/api/me/recent-environments")
			if rr.Code != http.StatusOK {
				t.Fatalf("GET /api/me/recent-environments = %d %s", rr.Code, rr.Body)
			}
			var recent struct {
				IDs []string `json:"environmentIds"`
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &recent); err != nil {
				t.Fatal(err)
			}
			slices.Sort(recent.IDs)
			if !slices.Equal(append([]string{}, recent.IDs...), ids) {
				t.Errorf("recent environments = %v, want %v", recent.IDs, ids)
			}

			// The fleet views read across environments, so they narrow the same way: the
			// environments here have no agent, so each one the account may read is named as
			// waiting for its first agent, and none it may not read is named or counted.
			var failing struct {
				Items       []json.RawMessage `json:"items"`
				NotIncluded []struct {
					EnvID  string `json:"envId"`
					Reason string `json:"reason"`
				} `json:"notIncluded"`
			}
			rr = e.send(a, http.MethodGet, "/api/fleet/failing")
			if rr.Code != http.StatusOK {
				t.Fatalf("GET /api/fleet/failing = %d %s", rr.Code, rr.Body)
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &failing); err != nil {
				t.Fatal(err)
			}
			named := make([]string, 0, len(failing.NotIncluded))
			for _, n := range failing.NotIncluded {
				named = append(named, n.EnvID)
				if n.Reason != "waiting_first_agent" {
					t.Errorf("fleet failing names %s as %q, want waiting_first_agent", n.EnvID, n.Reason)
				}
			}
			slices.Sort(named)
			if !slices.Equal(named, ids) || len(failing.Items) != 0 {
				t.Errorf("fleet failing names %v with %d items, want %v and none", named, len(failing.Items), ids)
			}

			var summary struct {
				Environments struct {
					Total int `json:"total"`
				} `json:"environments"`
				NotIncluded []struct {
					EnvID string `json:"envId"`
				} `json:"notIncluded"`
			}
			rr = e.send(a, http.MethodGet, "/api/fleet/summary")
			if rr.Code != http.StatusOK {
				t.Fatalf("GET /api/fleet/summary = %d %s", rr.Code, rr.Body)
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &summary); err != nil {
				t.Fatal(err)
			}
			named = named[:0]
			for _, n := range summary.NotIncluded {
				named = append(named, n.EnvID)
			}
			slices.Sort(named)
			if summary.Environments.Total != len(ids) || !slices.Equal(named, ids) {
				t.Errorf("fleet summary counts %d environments and names %v, want %d and %v", summary.Environments.Total, named, len(ids), ids)
			}

			// The search reads the same way: each environment the account may read is named as not searched
			// (none has an agent), and one it may not read is neither named nor searched when asked for by ID.
			var search struct {
				Results     []json.RawMessage `json:"results"`
				NotSearched []struct {
					EnvID  string `json:"envId"`
					Reason string `json:"reason"`
				} `json:"notSearched"`
			}
			rr = e.send(a, http.MethodGet, "/api/search?q=web")
			if rr.Code != http.StatusOK {
				t.Fatalf("GET /api/search = %d %s", rr.Code, rr.Body)
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &search); err != nil {
				t.Fatal(err)
			}
			named = named[:0]
			for _, n := range search.NotSearched {
				named = append(named, n.EnvID)
				if n.Reason != "waiting_first_agent" {
					t.Errorf("search names %s as %q, want waiting_first_agent", n.EnvID, n.Reason)
				}
			}
			slices.Sort(named)
			if !slices.Equal(named, ids) || len(search.Results) != 0 {
				t.Errorf("search names %v with %d results, want %v and none", named, len(search.Results), ids)
			}
			for _, other := range []string{envA, envB} {
				if slices.Contains(ids, other) {
					continue
				}
				search.NotSearched = nil
				rr = e.send(a, http.MethodGet, "/api/search?q=web&env="+other)
				if rr.Code != http.StatusOK {
					t.Fatalf("GET /api/search?env=%s = %d %s", other, rr.Code, rr.Body)
				}
				if err := json.Unmarshal(rr.Body.Bytes(), &search); err != nil {
					t.Fatal(err)
				}
				if len(search.NotSearched) != 0 || len(search.Results) != 0 {
					t.Errorf("search of %s, which this account may not read, names %+v with %d results, want nothing", other, search.NotSearched, len(search.Results))
				}
			}
		})
	}
}

// tokenPrincipal is a token scope on an owner's session: what a token of that
// owner with that scope would be (D-14). The owner is a real archetype account.
type tokenPrincipal struct {
	owner servertest.Archetype
	scope rbac.TokenScope
}

// tokenScope builds a scope of mode over the environments: nil is every
// environment, a non-nil slice (empty included) is that list.
func tokenScope(owner servertest.Archetype, mode rbac.TokenMode, envs []string) rbac.TokenScope {
	s := rbac.TokenScope{Mode: mode, EnvScope: rbac.TokenEnvsAll}
	if envs != nil {
		s.EnvScope, s.Envs = rbac.TokenEnvsListed, envs
	}
	s.ID = "tok-" + string(owner) + "-" + mode.String() + "-" + envsLabel(s)
	return s
}

// envsLabel names a scope's environments: "all", or "listed[A,B]".
func envsLabel(s rbac.TokenScope) string {
	if s.EnvScope != rbac.TokenEnvsListed {
		return "all"
	}
	names := make([]string, 0, len(s.Envs))
	for _, id := range s.Envs {
		switch id {
		case envA:
			names = append(names, "A")
		case envB:
			names = append(names, "B")
		default:
			names = append(names, id)
		}
	}
	return "listed[" + strings.Join(names, ",") + "]"
}

func (p tokenPrincipal) String() string {
	return string(p.owner) + " " + p.scope.Mode.String() + " token over " + envsLabel(p.scope)
}

// tokenGrants narrows an archetype's grant table by a token scope, written here
// from the D-05 rules and not from the Checker: an instance admin's token is
// Admin on every environment and never an instance admin (D-09); no extra is
// carried (D-06: every Extra is Never); a read scope caps every role at Viewer; a
// listed scope keeps a role on A only when A is listed and on B only when B is
// listed, folding the all-environments role into each listed one; listed [] keeps
// nothing.
func tokenGrants(a servertest.Archetype, scope rbac.TokenScope) servertest.Grants {
	g := servertest.GrantsOf(a)
	if g.InstanceAdmin {
		g.InstanceAdmin, g.OnA, g.OnB, g.OnAll = false, rbac.RoleNone, rbac.RoleNone, rbac.RoleAdmin
	}
	g.Extras = nil
	if scope.Mode == rbac.TokenModeRead {
		g.OnA, g.OnB, g.OnAll = min(g.OnA, rbac.RoleViewer), min(g.OnB, rbac.RoleViewer), min(g.OnAll, rbac.RoleViewer)
	}
	if scope.EnvScope == rbac.TokenEnvsListed {
		onA, onB := rbac.RoleNone, rbac.RoleNone
		if slices.Contains(scope.Envs, envA) {
			onA = max(g.OnA, g.OnAll)
		}
		if slices.Contains(scope.Envs, envB) {
			onB = max(g.OnB, g.OnAll)
		}
		g.OnA, g.OnB, g.OnAll = onA, onB, rbac.RoleNone
	}
	return g
}

// tokenCodes are the problem codes the token gate refuses with.
var tokenCodes = map[string]bool{
	rbac.TokenSessionRequired: true,
	rbac.TokenReadOnly:        true,
	rbac.TokenNotPermitted:    true,
	rbac.TokenWritesDisabled:  true,
}

// expectToken says what route rec must answer a token of owner a with scope on
// one environment, and the reason its permission.denied row must carry (empty
// when allowed). The class is servertest's hand-written expectation and the
// verdict servertest.ExpectedTokenVerdict, never the code under test. A refused
// class is a 403 with the token code for every environment, seen, unseen or
// missing, because the gate runs before visibility (D-05); a class that lets the
// scope through is judged by the archetype rules applied to tokenGrants.
func expectToken(t testing.TB, writesOn bool, a servertest.Archetype, scope rbac.TokenScope, rec httpx.RouteRecord, k kind, reg rbac.Permission, envID string) (outcome, string) {
	t.Helper()
	class, ok := servertest.ExpectedRouteClass(rec)
	if !ok {
		t.Errorf("%s %s: servertest.ExpectedRouteClass has no class for it; class the route there", rec.Method, rec.Path)
		return forbidden, rbac.TokenNotPermitted
	}
	if code := servertest.ExpectedTokenVerdict(class, rec.Method, scope.Mode, writesOn); code != "" {
		return forbidden, code
	}
	g := tokenGrants(a, scope)
	switch o := expectFor(g, k, reg, envID); {
	case o == unauthorized:
		return o, "unauthenticated"
	case o == notVisible:
		return o, "environment_not_visible"
	case o == forbidden && k == kindAudit:
		return o, "no_audit_scope"
	case o == forbidden && k == kindEnvInstance && expectFor(g, kindEnv, reg, envID) == allowed:
		// A narrowed token is never an instance admin.
		return o, "instance_admin_required"
	case o == forbidden:
		return o, "forbidden"
	default:
		return o, ""
	}
}

// judgeToken sends one request as the token principal and checks the answer and
// its audit row as the archetype driver does.
func (e *enforcement) judgeToken(t *testing.T, p tokenPrincipal, rec httpx.RouteRecord, k kind, reg rbac.Permission, envID string) {
	t.Helper()
	want, reason := expectToken(t, e.writesOn, p.owner, p.scope, rec, k, reg, envID)
	// The refusal coalescer folds a repeat of one user's refusal of one route,
	// reason and environment into a count (D-20), and the token principals of one
	// owner share the owner's user ID. Closing its windows first makes this
	// refusal a row of its own.
	if err := e.srv.Refusals().Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	path := fill(rec.Path, envID)
	scope := p.scope
	before := e.denials()
	rr := e.sendAs(p.owner, &scope, rec.Method, path)
	after := e.denials()
	who := p.String() + " on " + envID + " " + rec.Method + " " + path
	envRoute := k == kindEnv || k == kindEnvInstance

	if want == allowed {
		if rr.Code == http.StatusUnauthorized || rr.Code == http.StatusForbidden ||
			(envRoute && rr.Code == http.StatusNotFound && problemTypeOf(rr.Body.Bytes()) == "environment_not_found") {
			t.Errorf("%s: %d %s, but the scope lets the owner's grant through", who, rr.Code, rr.Body)
		}
		if after.count != before.count {
			t.Errorf("%s: an allowed request wrote %d permission.denied rows", who, after.count-before.count)
		}
		return
	}

	wantCode := map[outcome]int{unauthorized: http.StatusUnauthorized, forbidden: http.StatusForbidden, notVisible: http.StatusNotFound}[want]
	if rr.Code == http.StatusUnprocessableEntity || rr.Code >= http.StatusInternalServerError {
		t.Errorf("%s: a refusal answered %d, never 422 or 5xx: %s", who, rr.Code, rr.Body)
		return
	}
	if rr.Code != wantCode {
		t.Errorf("%s: %d %s, want %s (%s)", who, rr.Code, rr.Body, want, reason)
		return
	}
	switch got := problemTypeOf(rr.Body.Bytes()); {
	case tokenCodes[reason] && got != reason:
		t.Errorf("%s: problem type %q, want %q", who, got, reason)
	case want == notVisible && got != "environment_not_found":
		t.Errorf("%s: problem type %q, want environment_not_found", who, got)
	}
	if after.count != before.count+1 {
		t.Errorf("%s: permission.denied rows went from %d to %d, want one more", who, before.count, after.count)
		return
	}
	if after.target != rec.Method+" "+rec.Path || after.result != "denied" {
		t.Errorf("%s: audit row target %q result %q, want %q denied", who, after.target, after.result, rec.Method+" "+rec.Path)
	}
	if after.reason != reason {
		t.Errorf("%s: audit reason %q, want %q", who, after.reason, reason)
	}
	if (envRoute || (k == kindSelfEnv && want == notVisible)) && after.envID != envID {
		t.Errorf("%s: audit env_id %q, want the path value", who, after.envID)
	}
}

// tokenOwners are the owners of the token principals: every D-14 owner kind
// (Viewer, Operator, Admin and the instance admin), with the Viewer and Operator
// kinds held two ways each.
var tokenOwners = []servertest.Archetype{
	servertest.ArchetypeViewerA, servertest.ArchetypeViewerAll,
	servertest.ArchetypeOperatorA, servertest.ArchetypeOperatorAExec,
	servertest.ArchetypeEnvAdminA, servertest.ArchetypeInstanceAdmin,
}

// tokenEnvScopes are the environment scopes every owner's tokens are built
// with: nil is every environment; the rest are listed [A], listed [B] and
// listed [].
var tokenEnvScopes = [][]string{nil, {envA}, {envB}, {}}

// tokenPrincipals is the fixed table the token matrix judges (D-14, research
// Q1): every owner of tokenOwners x mode read and write x every scope of
// tokenEnvScopes, 48 principals. Nothing at run time adds to it or takes from it.
func tokenPrincipals() []tokenPrincipal {
	var out []tokenPrincipal
	for _, owner := range tokenOwners {
		for _, mode := range []rbac.TokenMode{rbac.TokenModeRead, rbac.TokenModeWrite} {
			for _, envs := range tokenEnvScopes {
				out = append(out, tokenPrincipal{owner: owner, scope: tokenScope(owner, mode, envs)})
			}
		}
	}
	return out
}

// walksEveryRoute says whether a principal is judged on every route: the read and
// write scopes over every environment of the instance admin and of env-admin-A,
// the highest-privilege owners, where narrowing matters most. Every other
// principal is judged on the route sample.
func walksEveryRoute(p tokenPrincipal) bool {
	return p.scope.EnvScope == rbac.TokenEnvsAll &&
		(p.owner == servertest.ArchetypeInstanceAdmin || p.owner == servertest.ArchetypeEnvAdminA)
}

// tokenRoute is a route record with the harness's view of it.
type tokenRoute struct {
	rec   httpx.RouteRecord
	k     kind
	reg   rbac.Permission
	class rbac.RouteClass
}

// tokenSample is the fixed route sample the narrower principals are judged on.
// The rule: sort the routes by path, then method; group them by (kind, expected
// class, method); take the first route of each group; add every route whose
// expected class is session-only. It returns the sampled routes, keyed
// "METHOD path", and the number of groups.
func tokenSample(routes []tokenRoute) (map[string]bool, int) {
	sorted := slices.Clone(routes)
	slices.SortFunc(sorted, func(a, b tokenRoute) int {
		if c := strings.Compare(a.rec.Path, b.rec.Path); c != 0 {
			return c
		}
		return strings.Compare(a.rec.Method, b.rec.Method)
	})
	type bucket struct {
		k      kind
		class  rbac.RouteClass
		method string
	}
	seen := map[bucket]bool{}
	sample := map[string]bool{}
	for _, r := range sorted {
		b := bucket{r.k, r.class, r.rec.Method}
		if !seen[b] {
			seen[b] = true
			sample[r.rec.Method+" "+r.rec.Path] = true
		}
		if r.class == rbac.RouteClassSessionOnly {
			sample[r.rec.Method+" "+r.rec.Path] = true
		}
	}
	return sample, len(seen)
}

// TestEveryRouteRefusesEveryArchetypeTokenScopeThatLacksItsClass is the
// enforcement matrix for token scopes (D-14): routes of the assembled server,
// judged with expectations written independently of the classification and the
// gate (servertest.ExpectedRouteClass, servertest.ExpectedTokenVerdict and
// tokenGrants).
//
// The principals are the fixed table of tokenPrincipals, 48 of them. The four
// scope-all principals of the instance admin and env-admin-A are judged on every
// route. The other 44 are judged on the fixed route sample of tokenSample: the
// first route of every (kind, expected class, method) group in path-then-method
// order, plus every session-only route. Environment routes are judged on
// environments A and B. The run time is measured and logged, and changes nothing
// that is judged.
func TestEveryRouteRefusesEveryArchetypeTokenScopeThatLacksItsClass(t *testing.T) {
	runTokenMatrix(t, newEnforcement(t))
}

// TestEveryRouteWithWritesOff runs the same matrix on a server built with
// TIERPLAN_API_TOKEN_WRITES=off (D-15, D-03). The principals, the sample and the
// assertions are the same; only the expectation's writes flag differs, so every
// route answers every write-mode principal as a read-mode principal would, except
// that the refusal is api_writes_disabled where only the write scope would have
// passed. A difference in a session-principal row is a bug, never an expectation
// to update.
func TestEveryRouteWithWritesOff(t *testing.T) {
	e := newEnforcementEnv(t, map[string]string{config.EnvAPITokenWrites: "off"})
	if e.writesOn {
		t.Fatal("the harness built with writes off reports writes on")
	}
	runTokenMatrix(t, e)
}

// runTokenMatrix judges every token principal on the routes of e's server and
// logs the run time, which changes nothing that is judged.
func runTokenMatrix(t *testing.T, e *enforcement) {
	t.Helper()
	start := time.Now()

	principals := tokenPrincipals()
	if len(principals) != 48 {
		t.Fatalf("the token principal table has %d entries, want 48 (D-14)", len(principals))
	}
	// Every owner keeps the listed [A] and listed [] scopes in both modes, so a
	// later edit cannot drop a D-14 variant unnoticed.
	for _, owner := range tokenOwners {
		for _, mode := range []rbac.TokenMode{rbac.TokenModeRead, rbac.TokenModeWrite} {
			for _, label := range []string{"all", "listed[A]", "listed[B]", "listed[]"} {
				if !slices.ContainsFunc(principals, func(p tokenPrincipal) bool {
					return p.owner == owner && p.scope.Mode == mode && envsLabel(p.scope) == label
				}) {
					t.Errorf("the token principal table has no %s %s scope over %s", owner, mode, label)
				}
			}
		}
	}
	var full, narrow []tokenPrincipal
	for _, p := range principals {
		if walksEveryRoute(p) {
			full = append(full, p)
		} else {
			narrow = append(narrow, p)
		}
	}
	if len(full) != 4 || len(narrow) != 44 {
		t.Fatalf("%d principals walk every route and %d the sample, want 4 and 44", len(full), len(narrow))
	}

	var routes []tokenRoute
	for _, rec := range e.srv.Routes() {
		k, reg := classify(rec)
		switch k {
		case kindSkip:
			continue
		case kindUnknown:
			t.Errorf("%s %s: the enforcement harness does not recognise its requirement %+v; add an expectation for it", rec.Method, rec.Path, rec.Req)
			continue
		}
		class, ok := servertest.ExpectedRouteClass(rec)
		if !ok {
			t.Errorf("%s %s: servertest.ExpectedRouteClass has no class for it; class the route there", rec.Method, rec.Path)
			continue
		}
		routes = append(routes, tokenRoute{rec: rec, k: k, reg: reg, class: class})
	}
	sample, buckets := tokenSample(routes)
	// Every listed scope must meet an environment route of class read called with
	// GET and one of class write, or the sample proves nothing about narrowing.
	var readGet, write bool
	for _, r := range routes {
		if !sample[r.rec.Method+" "+r.rec.Path] || r.k != kindEnv {
			continue
		}
		readGet = readGet || (r.class == rbac.RouteClassRead && r.rec.Method == http.MethodGet)
		write = write || r.class == rbac.RouteClassWrite
	}
	if !readGet || !write {
		t.Errorf("the route sample holds an environment read GET route: %v, an environment write route: %v; want both", readGet, write)
	}

	judged := map[rbac.RouteClass]int{}
	for _, r := range routes {
		judged[r.class]++
		envs := []string{envA}
		if r.k == kindEnv || r.k == kindSelfEnv || r.k == kindEnvInstance {
			envs = []string{envA, envB}
		}
		ps := full
		if sample[r.rec.Method+" "+r.rec.Path] {
			ps = principals
		}
		t.Run(r.rec.Method+" "+r.rec.Path, func(t *testing.T) {
			for _, envID := range envs {
				for _, p := range ps {
					e.judgeToken(t, p, r.rec, r.k, r.reg, envID)
				}
			}
		})
	}

	// The walk must have met every class a token can be refused or let through by.
	for _, c := range []rbac.RouteClass{rbac.RouteClassRead, rbac.RouteClassWrite, rbac.RouteClassNever, rbac.RouteClassSessionOnly} {
		if judged[c] == 0 {
			t.Errorf("no route of class %s was judged: the harness did not reach the registered routes", c)
		}
	}
	t.Logf("token driver: %d principals (%d on every route, %d on the sample); %d routes by class %v; %d buckets, %d sampled routes",
		len(principals), len(full), len(narrow), len(routes), judged, buckets, len(sample))
	t.Logf("token driver: wall time %s", time.Since(start))
}

// namedRoutes looks the routes up in the router by "METHOD pattern", so a renamed
// route fails by name instead of passing on a 404.
func namedRoutes(t *testing.T, e *enforcement, keys ...string) map[string]httpx.RouteRecord {
	t.Helper()
	byKey := map[string]httpx.RouteRecord{}
	for _, rec := range e.srv.Routes() {
		byKey[rec.Method+" "+rec.Path] = rec
	}
	out := map[string]httpx.RouteRecord{}
	for _, key := range keys {
		rec, ok := byKey[key]
		if !ok {
			t.Errorf("%s is not in the router", key)
			continue
		}
		out[key] = rec
	}
	return out
}

// tokenRefused asserts that the principal is refused route rec on environment A
// by the token gate with code: a 403 with the code as its problem type and one new
// permission.denied row with the code as its reason.
func (e *enforcement) tokenRefused(t *testing.T, p tokenPrincipal, rec httpx.RouteRecord, code string) {
	t.Helper()
	if err := e.srv.Refusals().Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	path := fill(rec.Path, envA)
	scope := p.scope
	before := e.denials()
	rr := e.sendAs(p.owner, &scope, rec.Method, path)
	after := e.denials()
	who := p.String() + " " + rec.Method + " " + path
	if rr.Code != http.StatusForbidden || problemTypeOf(rr.Body.Bytes()) != code {
		t.Errorf("%s: %d %s, want 403 %s", who, rr.Code, rr.Body, code)
	}
	if after.count != before.count+1 || after.reason != code || after.target != rec.Method+" "+rec.Path {
		t.Errorf("%s: audit rows %d to %d, newest reason %q target %q; want one more with %q", who, before.count, after.count, after.reason, after.target, code)
	}
}

// tokenNotRefused asserts that the policy lets the principal through to route
// rec's handler on environment A: whatever the handler then answers, it is no
// 401, 403 or token refusal, and no permission.denied row is written.
func (e *enforcement) tokenNotRefused(t *testing.T, p tokenPrincipal, rec httpx.RouteRecord) {
	t.Helper()
	path := fill(rec.Path, envA)
	scope := p.scope
	before := e.denials()
	rr := e.sendAs(p.owner, &scope, rec.Method, path)
	after := e.denials()
	who := p.String() + " " + rec.Method + " " + path
	if rr.Code == http.StatusUnauthorized || rr.Code == http.StatusForbidden || tokenCodes[problemTypeOf(rr.Body.Bytes())] {
		t.Errorf("%s: %d %s, want the policy to let it through", who, rr.Code, rr.Body)
	}
	if after.count != before.count {
		t.Errorf("%s: an allowed request wrote %d permission.denied rows", who, after.count-before.count)
	}
}

// readClassPosts are the read-class POST routes the named-routes test pins.
var readClassPosts = []string{
	"POST /api/env/{envId}/reconnect",
	"POST /api/env/{envId}/service-jobs/{jobId}/cancel",
	"POST /api/env/{envId}/janitor/preview",
	"POST /api/env/{envId}/stacks/{stackId}/render",
	"POST /api/env/{envId}/stacks/{stackId}/check",
}

// TestTokenScopesOnTheNamedRoutes pins the routes roadmap success criteria 2 and
// 3 name, by name, for the instance admin's read and write scopes over every
// environment.
func TestTokenScopesOnTheNamedRoutes(t *testing.T) {
	e := newEnforcement(t)
	owner := servertest.ArchetypeInstanceAdmin
	read := tokenPrincipal{owner: owner, scope: tokenScope(owner, rbac.TokenModeRead, nil)}
	write := tokenPrincipal{owner: owner, scope: tokenScope(owner, rbac.TokenModeWrite, nil)}
	both := []tokenPrincipal{read, write}

	// The shell WebSocket upgrade is refused before any upgrade: a plain 403,
	// never 101.
	t.Run("shell WebSocket", func(t *testing.T) {
		for _, rec := range namedRoutes(t, e, "GET /api/env/{envId}/shell-sessions/{sessionId}/ws") {
			for _, p := range both {
				e.tokenRefused(t, p, rec, rbac.TokenSessionRequired)
			}
		}
	})
	// Agent reconnect, service-job cancel and the read-only POSTs are read class:
	// a read scope may not POST them, a write scope reaches the handler.
	for _, key := range readClassPosts {
		t.Run(key, func(t *testing.T) {
			for _, rec := range namedRoutes(t, e, key) {
				e.tokenRefused(t, read, rec, rbac.TokenReadOnly)
				e.tokenNotRefused(t, write, rec)
			}
		})
	}
	// Credential reveal is for a signed-in person.
	for _, key := range []string{
		"POST /api/env/{envId}/stacks/{stackId}/files/reveal",
		"POST /api/env/{envId}/stacks/{stackId}/variables/{name}/reveal",
	} {
		t.Run(key, func(t *testing.T) {
			for _, rec := range namedRoutes(t, e, key) {
				for _, p := range both {
					e.tokenRefused(t, p, rec, rbac.TokenSessionRequired)
				}
			}
		})
	}
	// Backup files, backup export, audit export and TierPlan's own ingress (the
	// four InstanceAdminGate routes) are never for a token.
	for _, key := range []string{
		"GET /api/backup/files/{name}",
		"POST /api/backup/export",
		"GET /api/audit/export",
		"POST /api/env/{envId}/ingress/self/preview",
		"POST /api/env/{envId}/ingress/self",
		"POST /api/env/{envId}/ingress/self/off/preview",
		"DELETE /api/env/{envId}/ingress/self",
	} {
		t.Run(key, func(t *testing.T) {
			for _, rec := range namedRoutes(t, e, key) {
				for _, p := range both {
					e.tokenRefused(t, p, rec, rbac.TokenNotPermitted)
				}
			}
		})
	}
	// Every session-only route refuses every token scope.
	t.Run("every session-only route", func(t *testing.T) {
		n := 0
		for _, rec := range e.srv.Routes() {
			if class, ok := servertest.ExpectedRouteClass(rec); !ok || class != rbac.RouteClassSessionOnly {
				continue
			}
			n++
			for _, p := range both {
				e.tokenRefused(t, p, rec, rbac.TokenSessionRequired)
			}
		}
		if n < 19 {
			t.Errorf("the walk met %d session-only routes, want at least 19", n)
		}
		t.Logf("%d session-only routes judged", n)
	})
	// With write tokens off (D-15) a write scope acts as a read scope: the read
	// class POSTs it could reach refuse it as api_writes_disabled, a read scope
	// keeps token_read_only, and session_required and token_not_permitted are
	// never relabelled.
	t.Run("writes off", func(t *testing.T) {
		off := newEnforcementEnv(t, map[string]string{config.EnvAPITokenWrites: "off"})
		for _, key := range readClassPosts {
			for _, rec := range namedRoutes(t, off, key) {
				off.tokenRefused(t, write, rec, rbac.TokenWritesDisabled)
				off.tokenRefused(t, read, rec, rbac.TokenReadOnly)
			}
		}
		for _, rec := range namedRoutes(t, off, "GET /api/env/{envId}/shell-sessions/{sessionId}/ws") {
			for _, p := range both {
				off.tokenRefused(t, p, rec, rbac.TokenSessionRequired)
			}
		}
	})
}

// TestTokenUnseenEnvironmentAnswersLikeAMissingOne: a listed scope does not tell
// an environment outside its list from one that does not exist (D-05, D-08), and
// a refused class answers the same 403 whether the environment is in the list,
// outside it or missing, because the gate runs before visibility.
func TestTokenUnseenEnvironmentAnswersLikeAMissingOne(t *testing.T) {
	e := newEnforcement(t)
	owner := servertest.ArchetypeViewerAll
	p := tokenPrincipal{owner: owner, scope: tokenScope(owner, rbac.TokenModeRead, []string{envA})}
	scope := p.scope

	recs := namedRoutes(t, e, "GET /api/env/{envId}/summary", "DELETE /api/env/{envId}/address-space/keeps/{name}")
	if t.Failed() {
		return
	}
	if rr := e.sendAs(owner, &scope, http.MethodGet, "/api/env/"+envA+"/summary"); rr.Code == http.StatusNotFound || rr.Code == http.StatusForbidden {
		t.Errorf("%s: its own listed environment answers %d %s", p, rr.Code, rr.Body)
	}
	unseen := e.sendAs(owner, &scope, http.MethodGet, "/api/env/"+envB+"/summary")
	missing := e.sendAs(owner, &scope, http.MethodGet, "/api/env/"+envMissing+"/summary")
	if unseen.Code != http.StatusNotFound || problemTypeOf(unseen.Body.Bytes()) != "environment_not_found" ||
		unseen.Code != missing.Code || unseen.Body.String() != missing.Body.String() {
		t.Errorf("%s: environment B answers %d %s, a missing one %d %s; want the same 404 environment_not_found",
			p, unseen.Code, unseen.Body, missing.Code, missing.Body)
	}

	rec := recs["DELETE /api/env/{envId}/address-space/keeps/{name}"]
	var bodies []string
	for _, envID := range []string{envA, envB, envMissing} {
		rr := e.sendAs(owner, &scope, rec.Method, fill(rec.Path, envID))
		if rr.Code != http.StatusForbidden || problemTypeOf(rr.Body.Bytes()) != rbac.TokenReadOnly {
			t.Errorf("%s on %s %s: %d %s, want 403 %s", p, rec.Method, envID, rr.Code, rr.Body, rbac.TokenReadOnly)
		}
		bodies = append(bodies, rr.Body.String())
	}
	if bodies[0] != bodies[1] || bodies[1] != bodies[2] {
		t.Errorf("%s: a write route answers A, B and a missing environment with different bodies: %q", p, bodies)
	}
}
