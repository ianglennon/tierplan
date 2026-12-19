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

	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/server/servertest"
)

// These tests judge the committed openapi.json, not the in-memory document, so
// they check what is published. Each operation says in two keys what the
// request gate does with a token: security (which credentials are accepted) and
// x-tierplan-token (the least token access: read, write, session-only or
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
	case "session-only":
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
		add("x-tierplan-token is %q, want read, write, session-only or public", word)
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
	case "session-only":
		if !none.policyRefusedUnauthenticated() {
			add("published session-only: no credential answered %s, want the policy's 401", none)
		}
		for name, a := range map[string]gateAnswer{"read": read, "write": write} {
			if a.Problem != rbac.TokenSessionRequired && a.Problem != rbac.TokenNotPermitted {
				add("published session-only: a %s token answered %s, want session_required or token_not_permitted", name, a)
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

// TestOpenAPITokenClassMatchesGate is the tracer: four operations, one of each
// kind, are sent to the real gate and compared with what openapi.json says. The
// full walk over every operation is TestOpenAPITokenClassMatchesGateEverywhere.
func TestOpenAPITokenClassMatchesGate(t *testing.T) {
	want := map[string]string{
		"GET /api/fleet/summary":                         "read",
		"POST /api/env/{envId}/stacks/{stackId}/deploys": "write",
		"GET /api/me/tokens":                             "session-only",
		"GET /api/version":                               "public",
	}
	p := newGateProbe(t)
	seen := 0
	for _, op := range readCommittedOperations(t) {
		word, ok := want[op.key()]
		if !ok {
			continue
		}
		seen++
		if op.Token == nil || *op.Token != word {
			got := "<missing>"
			if op.Token != nil {
				got = *op.Token
			}
			t.Errorf("%s: published %s, want %s", op.key(), got, word)
		}
		for _, d := range p.judge(op) {
			t.Error(d)
		}
	}
	if seen != len(want) {
		t.Fatalf("found %d of the %d named operations in openapi.json", seen, len(want))
	}
}
