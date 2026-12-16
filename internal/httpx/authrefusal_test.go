// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package httpx

import (
	"errors"
	"net/http"
	"testing"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/rbac"
)

// authFunc adapts a function to an Authenticator.
type authFunc func(*http.Request) (*rbac.Principal, error)

func (f authFunc) Authenticate(r *http.Request) (*rbac.Principal, error) { return f(r) }

// testRefusal is a refusal shaped like the bearer's: 401 invalid_token with a
// challenge and audit details.
func testRefusal() *AuthRefusal {
	h := http.Header{}
	h.Set("WWW-Authenticate", `Bearer error="invalid_token"`)
	return &AuthRefusal{
		Status:  http.StatusUnauthorized,
		Type:    "invalid_token",
		Reason:  "token_revoked",
		Detail:  "The API token is not valid.",
		Header:  h,
		Details: map[string]string{"via": "bearer", "credential_id": "tok-1"},
	}
}

func refusing(err error) func(*Options) {
	return func(o *Options) {
		o.Authenticator = authFunc(func(*http.Request) (*rbac.Principal, error) { return nil, err })
	}
}

func TestAuthRefusal(t *testing.T) {
	t.Run("a protected route answers the refusal and audits the reason", func(t *testing.T) {
		f := newFixture(t, refusing(testRefusal()))
		rec := do(f.r.Handler(), http.MethodGet, "/api/audit")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401; body %s", rec.Code, rec.Body)
		}
		if got := problemType(t, rec); got != "invalid_token" {
			t.Fatalf("problem type = %q, want invalid_token", got)
		}
		if got := rec.Header().Get("WWW-Authenticate"); got != `Bearer error="invalid_token"` {
			t.Fatalf("WWW-Authenticate = %q", got)
		}
		e := one(t, f.audit)
		if e.Action != audit.ActionPermissionDenied || e.Result != audit.ResultDenied || e.Reason != "token_revoked" {
			t.Fatalf("entry = %+v, want a denied permission.denied with reason token_revoked", e)
		}
		if e.Actor.Type != audit.ActorAnonymous {
			t.Fatalf("actor type = %q, want anonymous", e.Actor.Type)
		}
		if e.Details["via"] != "bearer" || e.Details["credential_id"] != "tok-1" {
			t.Fatalf("details = %v, want via and credential_id", e.Details)
		}
		if e.TargetID != "GET /api/audit" {
			t.Fatalf("target = %q", e.TargetID)
		}
	})

	t.Run("a Public route answers the refusal, not anonymous", func(t *testing.T) {
		f := newFixture(t, refusing(testRefusal()))
		rec := do(f.r.Handler(), http.MethodGet, "/api/public")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401; body %s", rec.Code, rec.Body)
		}
		if got := one(t, f.audit).Reason; got != "token_revoked" {
			t.Fatalf("reason = %q", got)
		}
	})

	t.Run("a foreign Origin does not change the answer", func(t *testing.T) {
		f := newFixture(t, refusing(testRefusal()))
		rec := do(f.r.Handler(), http.MethodPost, "/api/public", header("Origin", "https://evil.example"))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401 (not origin_mismatch); body %s", rec.Code, rec.Body)
		}
		if got := problemType(t, rec); got != "invalid_token" {
			t.Fatalf("problem type = %q, want invalid_token", got)
		}
		if got := one(t, f.audit).Reason; got != "token_revoked" {
			t.Fatalf("reason = %q, want token_revoked", got)
		}
	})

	t.Run("a wrapped refusal is still answered", func(t *testing.T) {
		f := newFixture(t, refusing(errors.Join(errors.New("context"), testRefusal())))
		if rec := do(f.r.Handler(), http.MethodGet, "/api/audit"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
	})

	t.Run("a failed audit write answers 500", func(t *testing.T) {
		f := newFixture(t, refusing(testRefusal()))
		f.audit.err = errors.New("disk full")
		for _, path := range []string{"/api/audit", "/api/public"} {
			rec := do(f.r.Handler(), http.MethodGet, path)
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("%s: status = %d, want 500; body %s", path, rec.Code, rec.Body)
			}
			if rec.Header().Get("WWW-Authenticate") != "" {
				t.Fatalf("%s: a 500 carries the refusal's challenge", path)
			}
		}
	})

	t.Run("a plain error keeps today's behaviour", func(t *testing.T) {
		f := newFixture(t, refusing(errors.New("session store down")))
		if rec := do(f.r.Handler(), http.MethodGet, "/api/audit"); rec.Code != http.StatusInternalServerError {
			t.Fatalf("protected route status = %d, want 500", rec.Code)
		}
		if rec := do(f.r.Handler(), http.MethodGet, "/api/public"); rec.Code != http.StatusOK {
			t.Fatalf("Public route status = %d, want 200 (anonymous)", rec.Code)
		}
		if n := len(f.audit.all()); n != 0 {
			t.Fatalf("%d audit entries for a plain error, want 0", n)
		}
	})
}
