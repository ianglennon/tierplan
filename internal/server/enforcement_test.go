// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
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
}

func newEnforcement(t *testing.T) *enforcement {
	t.Helper()
	fl := pflag.NewFlagSet("enforcement", pflag.ContinueOnError)
	config.BindFlags(fl)
	env := map[string]string{"TIERPLAN_DATA_DIR": t.TempDir() + "/data"}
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
		ids: servertest.SeedArchetypes(t, srv.Store(), envA, envB),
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
}

// expectToken says what route rec must answer a token of owner a with scope on
// one environment, and the reason its permission.denied row must carry (empty
// when allowed). The class is servertest's hand-written expectation and the
// verdict servertest.ExpectedTokenVerdict, never the code under test. A refused
// class is a 403 with the token code for every environment, seen, unseen or
// missing, because the gate runs before visibility (D-05); a class that lets the
// scope through is judged by the archetype rules applied to tokenGrants.
func expectToken(t testing.TB, a servertest.Archetype, scope rbac.TokenScope, rec httpx.RouteRecord, k kind, reg rbac.Permission, envID string) (outcome, string) {
	t.Helper()
	class, ok := servertest.ExpectedRouteClass(rec)
	if !ok {
		t.Errorf("%s %s: servertest.ExpectedRouteClass has no class for it; class the route there", rec.Method, rec.Path)
		return forbidden, rbac.TokenNotPermitted
	}
	if code := servertest.ExpectedTokenVerdict(class, rec.Method, scope.Mode); code != "" {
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
	want, reason := expectToken(t, p.owner, p.scope, rec, k, reg, envID)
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

// TestEveryRouteRefusesEveryArchetypeTokenScopeThatLacksItsClass is the
// enforcement matrix for token scopes (D-14): every route of the assembled
// server, judged with expectations written independently of the classification
// and the gate (servertest.ExpectedRouteClass, servertest.ExpectedTokenVerdict
// and tokenGrants).
func TestEveryRouteRefusesEveryArchetypeTokenScopeThatLacksItsClass(t *testing.T) {
	start := time.Now()
	e := newEnforcement(t)
	principals := []tokenPrincipal{
		{owner: servertest.ArchetypeInstanceAdmin, scope: tokenScope(servertest.ArchetypeInstanceAdmin, rbac.TokenModeRead, nil)},
	}

	judged := map[rbac.RouteClass]int{}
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
		judged[class]++
		envs := []string{envA}
		if k == kindEnv || k == kindSelfEnv || k == kindEnvInstance {
			envs = []string{envA, envB}
		}
		t.Run(rec.Method+" "+rec.Path, func(t *testing.T) {
			for _, envID := range envs {
				for _, p := range principals {
					e.judgeToken(t, p, rec, k, reg, envID)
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
	t.Logf("token driver: routes judged by class %v in %s", judged, time.Since(start))
}
