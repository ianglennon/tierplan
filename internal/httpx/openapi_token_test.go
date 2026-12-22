// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package httpx

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/rbac"
)

// TestOpenAPITokenAccessByClass pins the word each kind of requirement and method
// is published as. The Read-class route called with POST is write, not read: a
// read-only token is refused there today (the adjacency edge).
func TestOpenAPITokenAccessByClass(t *testing.T) {
	rows := []struct {
		name   string
		req    rbac.Requirement
		method string
		want   string
	}{
		{"public", rbac.Public, http.MethodGet, TokenAccessPublic},
		{"public with POST", rbac.Public, http.MethodPost, TokenAccessPublic},
		{"read-class perm with GET", rbac.Require(rbac.PermEnvironmentsRead), http.MethodGet, TokenAccessRead},
		{"read-class perm with HEAD", rbac.Require(rbac.PermEnvironmentsRead), http.MethodHead, TokenAccessRead},
		{"read-class perm with POST", rbac.Require(rbac.PermEnvironmentsRead), http.MethodPost, TokenAccessWrite},
		{"read-class perm with DELETE", rbac.Require(rbac.PermEnvironmentsRead), http.MethodDelete, TokenAccessWrite},
		{"write-class perm with GET", rbac.Require(rbac.PermImagesPull), http.MethodGet, TokenAccessWrite},
		{"write-class perm with POST", rbac.Require(rbac.PermImagesPull), http.MethodPost, TokenAccessWrite},
		{"never-class perm", rbac.Require(rbac.PermUsersManage), http.MethodGet, TokenAccessNever},
		{"never by name", rbac.Require(rbac.PermEnvironmentsAccess), http.MethodGet, TokenAccessNever},
		{"self-service read with GET", rbac.SelfServiceRead, http.MethodGet, TokenAccessRead},
		{"self-service write", rbac.SelfServiceWrite, http.MethodPost, TokenAccessWrite},
		{"self-service session-only", rbac.SelfServiceSessionOnly, http.MethodPost, TokenAccessSessionOnly},
		{"self-service never", rbac.SelfService.NeverForTokens("test"), http.MethodGet, TokenAccessNever},
		{"perm made session-only", rbac.Require(rbac.PermEnvironmentsRead).SessionOnlyForTokens("test"), http.MethodGet, TokenAccessSessionOnly},
	}
	for _, row := range rows {
		got, err := tokenAccess(row.req, row.method)
		if err != nil {
			t.Errorf("%s: %v", row.name, err)
			continue
		}
		if got != row.want {
			t.Errorf("%s: published %q, want %q", row.name, got, row.want)
		}
	}
}

// TestOpenAPITokenAccessRefusesAnUnclassableRequirement: an error from the
// registry is an error here, and Register turns it into a panic.
func TestOpenAPITokenAccessRefusesAnUnclassableRequirement(t *testing.T) {
	if _, err := tokenAccess(rbac.Requirement{Perm: "no.such.permission", Scope: rbac.ScopeGlobal}, http.MethodGet); err == nil {
		t.Fatal("a permission that is not in the registry was classed")
	}
}

// operationJSON registers one operation and returns its JSON in the document.
func operationJSON(t *testing.T, r *Router) map[string]any {
	t.Helper()
	raw, err := json.Marshal(r.API().OpenAPI())
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths map[string]map[string]map[string]any `json:"paths"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	for _, item := range doc.Paths {
		for _, op := range item {
			return op
		}
	}
	t.Fatal("the document has no operation")
	return nil
}

// registerOne registers one operation on a new router with the requirement.
func registerOne(method, path string, req rbac.Requirement, tweak func(*huma.Operation)) *Router {
	r := New(Options{})
	op := huma.Operation{OperationID: "op", Method: method, Path: path}
	if tweak != nil {
		tweak(&op)
	}
	if strings.Contains(path, "{envId}") {
		Register(r, op, req, echoEnv)
	} else {
		Register(r, op, req, echo)
	}
	return r
}

// TestOpenAPIRegisterPublishesSecurityAndWord checks the JSON of one operation of
// each kind: the order of the schemes, a public operation's empty list present in
// the JSON, and the non-null empty scope lists.
func TestOpenAPIRegisterPublishesSecurityAndWord(t *testing.T) {
	rows := []struct {
		name         string
		method, path string
		req          rbac.Requirement
		word         string
		security     string
	}{
		{"read", http.MethodGet, "/api/env/{envId}/x", rbac.Require(rbac.PermEnvironmentsRead), "read", `[{"bearerAuth":[]},{"sessionCookie":[]}]`},
		{"read-class POST", http.MethodPost, "/api/env/{envId}/x", rbac.Require(rbac.PermEnvironmentsRead), "write", `[{"bearerAuth":[]},{"sessionCookie":[]}]`},
		{"never", http.MethodGet, "/api/x", rbac.Require(rbac.PermUsersManage), "never", `[{"sessionCookie":[]}]`},
		{"session-only", http.MethodPost, "/api/x", rbac.SelfServiceSessionOnly, "session-only", `[{"sessionCookie":[]}]`},
		{"public", http.MethodGet, "/api/x", rbac.Public, "public", `[]`},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			op := operationJSON(t, registerOne(row.method, row.path, row.req, nil))
			if got := op[TokenExtension]; got != row.word {
				t.Errorf("%s = %v, want %q", TokenExtension, got, row.word)
			}
			sec, present := op["security"]
			if !present {
				t.Fatalf("the security key is missing from the JSON: %v", op)
			}
			got, _ := json.Marshal(sec)
			if string(got) != row.security {
				t.Errorf("security = %s, want %s", got, row.security)
			}
		})
	}
}

// TestOpenAPIDocumentDeclaresTwoSchemesAndNoGlobalSecurity: the two schemes are
// declared with the facts a reader needs, and the document carries no security of
// its own, so an operation that is missed cannot inherit a claim.
func TestOpenAPIDocumentDeclaresTwoSchemesAndNoGlobalSecurity(t *testing.T) {
	r := registerOne(http.MethodGet, "/api/x", rbac.Public, nil)
	raw, err := json.Marshal(r.API().OpenAPI())
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Security   json.RawMessage `json:"security"`
		Components struct {
			SecuritySchemes map[string]map[string]any `json:"securitySchemes"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Security != nil {
		t.Errorf("the document has a document-wide security: %s", doc.Security)
	}
	var names []string
	for name := range doc.Components.SecuritySchemes {
		names = append(names, name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{SchemeBearer, SchemeSession}) {
		t.Fatalf("schemes %v, want %s and %s", names, SchemeBearer, SchemeSession)
	}

	bearer := doc.Components.SecuritySchemes[SchemeBearer]
	if bearer["type"] != "http" || bearer["scheme"] != "bearer" {
		t.Errorf("the bearer scheme is %v, want http bearer", bearer)
	}
	if _, ok := bearer["bearerFormat"]; ok {
		t.Error("the bearer scheme has a bearerFormat: the token is opaque, not a JWT")
	}
	if d, _ := bearer["description"].(string); !strings.Contains(d, "Authorization") || !strings.Contains(d, "URL") {
		t.Errorf("the bearer description does not name the header and the URL rule: %q", d)
	}

	session := doc.Components.SecuritySchemes[SchemeSession]
	if session["type"] != "apiKey" || session["in"] != "cookie" || session["name"] != "__Host-tierplan_session" {
		t.Errorf("the session scheme is %v, want an apiKey cookie called __Host-tierplan_session", session)
	}
	d, _ := session["description"].(string)
	for _, want := range []string{"X-CSRF-Token", "Origin", "__Secure-tierplan_session"} {
		if !strings.Contains(d, want) {
			t.Errorf("the session description does not name %q: %q", want, d)
		}
	}
}

// TestOpenAPIRegisterKeepsExtensionsOfItsOwn: an operation registered with an
// extension of its own keeps it beside x-tierplan-token, and the caller's map is
// not changed.
func TestOpenAPIRegisterKeepsExtensionsOfItsOwn(t *testing.T) {
	own := map[string]any{"x-own": "kept"}
	r := registerOne(http.MethodGet, "/api/x", rbac.Public, func(op *huma.Operation) { op.Extensions = own })
	op := operationJSON(t, r)
	if op["x-own"] != "kept" {
		t.Errorf("the operation's own extension is gone: %v", op)
	}
	if op[TokenExtension] != TokenAccessPublic {
		t.Errorf("%s = %v, want %q", TokenExtension, op[TokenExtension], TokenAccessPublic)
	}
	if _, ok := own[TokenExtension]; ok {
		t.Error("Register wrote into the caller's Extensions map")
	}
}

// TestOpenAPIRegisterRefusesARouteThatStatesItsOwn: Register is the only place
// that sets the two values, so a route that sets one panics at registration.
func TestOpenAPIRegisterRefusesARouteThatStatesItsOwn(t *testing.T) {
	cases := map[string]func(*huma.Operation){
		"security":  func(op *huma.Operation) { op.Security = []map[string][]string{{"bearerAuth": {}}} },
		"extension": func(op *huma.Operation) { op.Extensions = map[string]any{TokenExtension: "read"} },
	}
	for name, tweak := range cases {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Error("registering a route that states its own value did not panic")
				}
			}()
			registerOne(http.MethodGet, "/api/x", rbac.Public, tweak)
		})
	}
}
