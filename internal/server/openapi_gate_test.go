// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/server"
	"github.com/ianglennon/tierplan/internal/server/servertest"
)

// These tests judge the committed openapi.json, not the in-memory document, so
// they check what is published. Each operation says in two keys what the
// request gate does with a token: security (which credentials are accepted) and
// x-tierplan-token (the least token access: read, write, never, session-only or
// public). The tests send no credential, a read token and a write token to the
// operation through the real policy middleware and fail when an answer
// disagrees with what the document says.

// docOperation is one operation of openapi.json as far as the gate tests read it.
type docOperation struct {
	Method, Path string
	// Security is nil when the key is missing, and a non-nil empty slice when the
	// document says the operation needs no credential.
	Security *[]map[string][]string
	// Token is nil when the operation has no x-tierplan-token.
	Token *string
}

func (o docOperation) key() string { return o.Method + " " + o.Path }

// docOperationMethods are the keys of a path item that are operations.
var docOperationMethods = []string{"get", "put", "post", "delete", "options", "head", "patch", "trace"}

// readCommittedOperations reads ../../openapi.json and returns every operation.
func readCommittedOperations(t *testing.T) []docOperation {
	t.Helper()
	raw, err := os.ReadFile("../../openapi.json")
	if err != nil {
		t.Fatalf("read openapi.json: %v (run make gen)", err)
	}
	var doc struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse openapi.json: %v", err)
	}
	var ops []docOperation
	for path, item := range doc.Paths {
		for _, m := range docOperationMethods {
			rawOp, ok := item[m]
			if !ok {
				continue
			}
			var o struct {
				Security *[]map[string][]string `json:"security"`
				Token    *string                `json:"x-tierplan-token"`
			}
			if err := json.Unmarshal(rawOp, &o); err != nil {
				t.Fatalf("parse %s %s: %v", strings.ToUpper(m), path, err)
			}
			ops = append(ops, docOperation{Method: strings.ToUpper(m), Path: path, Security: o.Security, Token: o.Token})
		}
	}
	slices.SortFunc(ops, func(a, b docOperation) int { return strings.Compare(a.key(), b.key()) })
	return ops
}

// gateAnswer is what the gate answered one request with.
type gateAnswer struct {
	Status  int
	Problem string
	Detail  string
}

// policyUnauthenticatedDetail is the detail of the policy middleware's own 401,
// which tells it apart from a handler that answers 401 for another reason.
const policyUnauthenticatedDetail = "Sign in to continue."

func (a gateAnswer) String() string {
	return fmt.Sprintf("%d %q", a.Status, a.Problem)
}

// policyRefusedUnauthenticated reports whether the answer is the policy's 401.
func (a gateAnswer) policyRefusedUnauthenticated() bool {
	return a.Status == http.StatusUnauthorized && a.Detail == policyUnauthenticatedDetail
}

// pinnedSecurity is the security list a document must carry for a token word.
func pinnedSecurity(word string) ([]map[string][]string, bool) {
	switch word {
	case "read", "write":
		return []map[string][]string{{"bearerAuth": {}}, {"sessionCookie": {}}}, true
	case "never", "session-only":
		return []map[string][]string{{"sessionCookie": {}}}, true
	case "public":
		return []map[string][]string{}, true
	}
	return nil, false
}

// compareOperationToGate returns the differences, by name, between what the
// document says about an operation and the three answers the gate gave it: with
// no credential, with a read token and with a write token. An empty result
// means the document and the gate agree. It is a function of its own so a test
// can feed it wrong documents and see that each one is reported.
func compareOperationToGate(op docOperation, none, read, write gateAnswer) []string {
	var diffs []string
	add := func(format string, args ...any) {
		diffs = append(diffs, op.key()+": "+fmt.Sprintf(format, args...))
	}
	if op.Token == nil {
		add("has no x-tierplan-token")
		return diffs
	}
	word := *op.Token
	want, known := pinnedSecurity(word)
	if !known {
		add("x-tierplan-token is %q, want read, write, never, session-only or public", word)
		return diffs
	}
	switch {
	case op.Security == nil:
		add("has no security key; the document says %q", word)
	case !securityEqual(*op.Security, want):
		add("security is %v, want %v for %q", *op.Security, want, word)
	}

	refusal := func(a gateAnswer) bool { return isTokenRefusal(a.Problem) }
	switch word {
	case "read":
		if !none.policyRefusedUnauthenticated() {
			add("published read: no credential answered %s, want the policy's 401", none)
		}
		if refusal(read) {
			add("published read: a read token was refused (%s)", read)
		}
		if refusal(write) {
			add("published read: a write token was refused (%s)", write)
		}
	case "write":
		if !none.policyRefusedUnauthenticated() {
			add("published write: no credential answered %s, want the policy's 401", none)
		}
		if read.Problem != rbac.TokenReadOnly {
			add("published write: a read token answered %s, want a %s refusal", read, rbac.TokenReadOnly)
		}
		if refusal(write) {
			add("published write: a write token was refused (%s)", write)
		}
	case "never":
		if !none.policyRefusedUnauthenticated() {
			add("published never: no credential answered %s, want the policy's 401", none)
		}
		for name, a := range map[string]gateAnswer{"read": read, "write": write} {
			if a.Problem != rbac.TokenNotPermitted {
				add("published never: a %s token answered %s, want %s", name, a, rbac.TokenNotPermitted)
			}
		}
	case "session-only":
		if !none.policyRefusedUnauthenticated() {
			add("published session-only: no credential answered %s, want the policy's 401", none)
		}
		for name, a := range map[string]gateAnswer{"read": read, "write": write} {
			if a.Problem != rbac.TokenSessionRequired {
				add("published session-only: a %s token answered %s, want %s", name, a, rbac.TokenSessionRequired)
			}
		}
	case "public":
		for name, a := range map[string]gateAnswer{"no credential": none, "a read token": read, "a write token": write} {
			if a.policyRefusedUnauthenticated() {
				add("published public: %s was refused by the policy (%s)", name, a)
			}
			if refusal(a) {
				add("published public: %s got a token refusal (%s)", name, a)
			}
		}
	}
	return diffs
}

func securityEqual(got, want []map[string][]string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if len(got[i]) != len(want[i]) {
			return false
		}
		for name, scopes := range want[i] {
			g, ok := got[i][name]
			if !ok || len(g) != len(scopes) {
				return false
			}
		}
	}
	return true
}

// gateProbe sends the three requests to one operation through the real server.
type gateProbe struct {
	s           *bearerServer
	read, write string
}

func newGateProbe(t *testing.T) *gateProbe {
	t.Helper()
	s := newBearerServer(t, nil, nil)
	// A viewer who sees every environment: a write route stops at the permission
	// check, so no handler changes the seeded state.
	read, _ := s.mintScoped(servertest.ArchetypeViewerAll, "gate-read", "read", "all", nil, nil)
	write, _ := s.mintScoped(servertest.ArchetypeViewerAll, "gate-write", "write", "all", nil, nil)
	return &gateProbe{s: s, read: read, write: write}
}

func (p *gateProbe) ask(method, path, token string) gateAnswer {
	p.s.t.Helper()
	rec := p.s.call(bearerCall{Method: method, Path: path, Token: token})
	var body struct {
		Type   string `json:"type"`
		Detail string `json:"detail"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return gateAnswer{Status: rec.Code, Problem: body.Type, Detail: body.Detail}
}

// judge sends the three requests to op and returns the differences.
func (p *gateProbe) judge(op docOperation) []string {
	p.s.t.Helper()
	path := fill(op.Path, envA)
	none := p.ask(op.Method, path, "")
	read := p.ask(op.Method, path, p.read)
	write := p.ask(op.Method, path, p.write)
	return compareOperationToGate(op, none, read, write)
}

// namedOperations are five operations, one of each kind, whose published word is
// written out here, so the walk is also anchored to words a person chose.
var namedOperations = map[string]string{
	"GET /api/fleet/summary":                         "read",
	"POST /api/env/{envId}/stacks/{stackId}/deploys": "write",
	"GET /api/audit":                                 "never",
	"GET /api/me/tokens":                             "session-only",
	"GET /api/version":                               "public",
}

// TestOpenAPITokenClassMatchesGate walks every operation of the committed
// openapi.json (D-05): it sends the operation no credential, a read token and a
// write token through the real policy middleware, and fails by name where an
// answer disagrees with the operation's security or x-tierplan-token. The walk
// is the one check that does not trust the function Register computed the words
// from, because it asks the running gate.
//
// Any answer other than a token refusal counts as passing the token gate: a 403
// without a code, a 404, a 409 and a 422 all come from behind it. The tokens
// belong to a viewer who sees every environment, so a write route stops at the
// permission check and no handler changes the seeded state. Every request has an
// address of its own, so the failed-attempt limiter plays no part, and nothing
// here sleeps or polls.
func TestOpenAPITokenClassMatchesGate(t *testing.T) {
	ops := readCommittedOperations(t)
	if len(ops) == 0 {
		t.Fatal("openapi.json has no operations")
	}
	p := newGateProbe(t)
	counts := map[string]int{}
	seenNamed := 0
	for _, op := range ops {
		if op.Token != nil {
			counts[*op.Token]++
		}
		if word, ok := namedOperations[op.key()]; ok {
			seenNamed++
			if op.Token == nil || *op.Token != word {
				got := "no x-tierplan-token"
				if op.Token != nil {
					got = *op.Token
				}
				t.Errorf("%s: published %s, want %s", op.key(), got, word)
			}
		}
		for _, d := range p.judge(op) {
			t.Error(d)
		}
	}
	if seenNamed != len(namedOperations) {
		t.Errorf("found %d of the %d named operations in openapi.json", seenNamed, len(namedOperations))
	}
	// The totals change with every new route, so they are logged and not pinned.
	t.Logf("%d operations: read %d, write %d, never %d, session-only %d, public %d",
		len(ops), counts["read"], counts["write"], counts["never"], counts["session-only"], counts["public"])
}

// TestOpenAPITokenClassCheckBites feeds the comparison wrong documents and
// requires each to be reported by the operation's name, so the walk cannot pass
// by comparing nothing. The right documents are reported clean.
func TestOpenAPITokenClassCheckBites(t *testing.T) {
	str := func(s string) *string { return &s }
	sec := func(names ...string) *[]map[string][]string {
		out := make([]map[string][]string, 0, len(names))
		for _, n := range names {
			out = append(out, map[string][]string{n: {}})
		}
		return &out
	}
	unauthenticated := gateAnswer{Status: http.StatusUnauthorized, Detail: policyUnauthenticatedDetail}
	passes := gateAnswer{Status: http.StatusForbidden}
	readOnly := gateAnswer{Status: http.StatusForbidden, Problem: rbac.TokenReadOnly}
	sessionRequired := gateAnswer{Status: http.StatusForbidden, Problem: rbac.TokenSessionRequired}
	notPermitted := gateAnswer{Status: http.StatusForbidden, Problem: rbac.TokenNotPermitted}
	open := gateAnswer{Status: http.StatusOK}
	opWith := func(word string, security *[]map[string][]string) docOperation {
		return docOperation{Method: "GET", Path: "/api/x", Security: security, Token: str(word)}
	}

	// What the gate does with each kind of route.
	readRoute := [3]gateAnswer{unauthenticated, passes, passes}
	writeRoute := [3]gateAnswer{unauthenticated, readOnly, passes}
	sessionRoute := [3]gateAnswer{unauthenticated, sessionRequired, sessionRequired}
	neverRoute := [3]gateAnswer{unauthenticated, notPermitted, notPermitted}
	publicRoute := [3]gateAnswer{open, open, open}

	right := []struct {
		name    string
		op      docOperation
		answers [3]gateAnswer
	}{
		{"read", opWith("read", sec("bearerAuth", "sessionCookie")), readRoute},
		{"write", opWith("write", sec("bearerAuth", "sessionCookie")), writeRoute},
		{"never", opWith("never", sec("sessionCookie")), neverRoute},
		{"session-only", opWith("session-only", sec("sessionCookie")), sessionRoute},
		{"public", opWith("public", sec()), publicRoute},
	}
	for _, c := range right {
		if diffs := compareOperationToGate(c.op, c.answers[0], c.answers[1], c.answers[2]); len(diffs) != 0 {
			t.Errorf("the right document for a %s route was reported: %v", c.name, diffs)
		}
	}

	wrong := []struct {
		name    string
		op      docOperation
		answers [3]gateAnswer
	}{
		{"a read route published as write", opWith("write", sec("bearerAuth", "sessionCookie")), readRoute},
		{"a write route published as read", opWith("read", sec("bearerAuth", "sessionCookie")), writeRoute},
		{"a session-only route published as read", opWith("read", sec("bearerAuth", "sessionCookie")), sessionRoute},
		{"a session-only route published as write", opWith("write", sec("bearerAuth", "sessionCookie")), sessionRoute},
		{"a read route published as session-only", opWith("session-only", sec("sessionCookie")), readRoute},
		{"a never route published as session-only", opWith("session-only", sec("sessionCookie")), neverRoute},
		{"a session-only route published as never", opWith("never", sec("sessionCookie")), sessionRoute},
		{"a never route published as read", opWith("read", sec("bearerAuth", "sessionCookie")), neverRoute},
		{"a never route that offers a bearer", opWith("never", sec("bearerAuth", "sessionCookie")), neverRoute},
		{"a public route published as read", opWith("read", sec("bearerAuth", "sessionCookie")), publicRoute},
		{"a read route published as public", opWith("public", sec()), readRoute},
		{"a public route with the security key missing", opWith("public", nil), publicRoute},
		{"a read route with the security key missing", opWith("read", nil), readRoute},
		{"a security list in the wrong order", opWith("read", sec("sessionCookie", "bearerAuth")), readRoute},
		{"a read route that leaves out the session", opWith("read", sec("bearerAuth")), readRoute},
		{"a session-only route that offers a bearer", opWith("session-only", sec("bearerAuth", "sessionCookie")), sessionRoute},
		{"an operation with no extension", docOperation{Method: "GET", Path: "/api/x", Security: sec("bearerAuth", "sessionCookie")}, readRoute},
		{"an operation with an unknown word", opWith("readable", sec("bearerAuth", "sessionCookie")), readRoute},
	}
	for _, c := range wrong {
		diffs := compareOperationToGate(c.op, c.answers[0], c.answers[1], c.answers[2])
		if len(diffs) == 0 {
			t.Errorf("%s was not reported", c.name)
			continue
		}
		for _, d := range diffs {
			if !strings.HasPrefix(d, "GET /api/x: ") {
				t.Errorf("%s: a difference does not name the operation: %q", c.name, d)
			}
		}
	}
}

// TestOpenAPITokenClassMatchesTheHandTable compares the document with the
// expectations written by hand in servertest (tokenclasses.go), which call
// neither the registry's classing code nor the token verdict function, so a bug
// in that code cannot hide by agreeing with itself. The twelve routes of
// reviewedReadClassWrites, Read-class routes called with a method other than GET
// or HEAD, must read write.
func TestOpenAPITokenClassMatchesTheHandTable(t *testing.T) {
	records := map[string]httpx.RouteRecord{}
	for _, rec := range server.NewRouter(server.RouterDeps{}).Routes() {
		if !rec.Exempt {
			records[routeKey(rec)] = rec
		}
	}
	published := map[string]string{}
	for _, op := range readCommittedOperations(t) {
		if op.Token == nil {
			t.Errorf("%s has no x-tierplan-token", op.key())
			continue
		}
		published[op.key()] = *op.Token
		rec, ok := records[op.key()]
		if !ok {
			t.Errorf("%s is published and has no route record", op.key())
			continue
		}
		class, known := servertest.ExpectedRouteClass(rec)
		if !known {
			t.Errorf("%s: the hand table has no class for it; add one after review", op.key())
			continue
		}
		if want := expectedWord(class, rec.Method); *op.Token != want {
			t.Errorf("%s: published %s, the hand table gives %s (class %s)", op.key(), *op.Token, want, class)
		}
	}
	if len(reviewedReadClassWrites) != 12 {
		t.Errorf("reviewedReadClassWrites has %d entries, want 12", len(reviewedReadClassWrites))
	}
	for _, k := range reviewedReadClassWrites {
		if published[k] != "write" {
			t.Errorf("%s is a Read-class route called with a method that is not GET or HEAD: published %q, want write", k, published[k])
		}
	}
}

// expectedWord is the published word the hand-written verdicts give a route of
// class called with method: public for a public route, read when a read token
// gets through, write when only a write token does, never when a write token is
// refused with token_not_permitted, session-only otherwise.
func expectedWord(class rbac.RouteClass, method string) string {
	switch {
	case class == rbac.RouteClassPublic:
		return "public"
	case servertest.ExpectedTokenVerdict(class, method, rbac.TokenModeRead, true) == "":
		return "read"
	case servertest.ExpectedTokenVerdict(class, method, rbac.TokenModeWrite, true) == "":
		return "write"
	}
	if servertest.ExpectedTokenVerdict(class, method, rbac.TokenModeWrite, true) == rbac.TokenNotPermitted {
		return "never"
	}
	return "session-only"
}

// guardedRoutes are the records mounted with Router.Guarded: streams, shells,
// downloads and uploads that huma cannot model, so they are not in openapi.json
// (D-06). A new route that is missing from the document and from this list fails
// the test: either it is one of these (add it here after looking at it) or it was
// registered in a way that hides it from the contract.
var guardedRoutes = []string{
	"DELETE /api/setup/restore/upload",
	"GET /api/env/{envId}/containers/stats/stream",
	"GET /api/env/{envId}/containers/{containerId}/logs/download",
	"GET /api/env/{envId}/containers/{containerId}/logs/stream",
	"GET /api/env/{envId}/containers/{containerId}/stats/stream",
	"GET /api/env/{envId}/events/stream",
	"GET /api/env/{envId}/ingress/jobs/{jobId}/stream",
	"GET /api/env/{envId}/janitor/runs/{runId}/stream",
	"GET /api/env/{envId}/nodes/stats/stream",
	"GET /api/env/{envId}/services/stats/stream",
	"GET /api/env/{envId}/services/{serviceId}/logs/download",
	"GET /api/env/{envId}/services/{serviceId}/logs/stream",
	"GET /api/env/{envId}/services/{serviceId}/stats/stream",
	"GET /api/env/{envId}/shell-sessions/{sessionId}/ws",
	"GET /api/env/{envId}/stacks/{stackId}/deploys/{jobId}/stream",
	"GET /api/env/{envId}/stacks/{stackId}/logs/download",
	"GET /api/env/{envId}/stacks/{stackId}/logs/stream",
	"GET /api/env/{envId}/unmanaged-stacks/{name}/logs/download",
	"GET /api/env/{envId}/unmanaged-stacks/{name}/logs/stream",
	"GET /api/env/{envId}/update-jobs/{jobId}/stream",
	"GET /api/env/{envId}/vulns/scan/jobs/{jobId}/stream",
	"GET /api/environments/stream",
	"GET /api/https/acme/runs/{jobId}/stream",
	"GET /api/pulls/{jobId}/stream",
	"POST /api/backup/restore/upload",
	"POST /api/setup/restore/upload",
}

// TestOpenAPIListsEveryTypedRoute checks both directions (D-06): each route
// record of the router is an operation of the document or is a Guarded or Exempt
// one, and each operation has a record.
func TestOpenAPIListsEveryTypedRoute(t *testing.T) {
	records := map[string]httpx.RouteRecord{}
	for _, rec := range server.NewRouter(server.RouterDeps{}).Routes() {
		records[routeKey(rec)] = rec
	}
	inDocument := map[string]bool{}
	counts := map[string]int{}
	for _, op := range readCommittedOperations(t) {
		inDocument[op.key()] = true
		if _, ok := records[op.key()]; !ok {
			t.Errorf("%s is in openapi.json and has no route record", op.key())
		}
		if op.Token != nil {
			counts[*op.Token]++
		}
	}
	guarded := map[string]bool{}
	for _, k := range guardedRoutes {
		guarded[k] = true
		rec, ok := records[k]
		switch {
		case !ok:
			t.Errorf("%s is in the guarded list and is not a route record", k)
		case rec.Exempt:
			t.Errorf("%s is in the guarded list and is an Exempt record", k)
		case inDocument[k]:
			t.Errorf("%s is in the guarded list and is in openapi.json", k)
		}
	}
	for k, rec := range records {
		if rec.Exempt || inDocument[k] || guarded[k] {
			continue
		}
		t.Errorf("%s is a route record that is not in openapi.json, not Exempt and not in the guarded list", k)
	}
	t.Logf("%d operations: read %d, write %d, never %d, session-only %d, public %d; %d guarded",
		len(inDocument), counts["read"], counts["write"], counts["never"], counts["session-only"], counts["public"], len(guarded))
}
