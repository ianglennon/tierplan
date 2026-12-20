// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package auth_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/internal/store/storetest"
)

// fakeSession is a session authenticator that records how often it is asked and
// answers with a fixed principal. It is also a SessionRechecker.
type fakeSession struct {
	auths     atomic.Int32
	rechecks  atomic.Int32
	recheckOK atomic.Bool
}

var sessionPrincipal = rbac.Principal{Type: rbac.PrincipalUser, ID: "session-user", Name: "session-user", SessionIDHash: []byte("hash")}

func (f *fakeSession) Authenticate(*http.Request) (*rbac.Principal, error) {
	f.auths.Add(1)
	p := sessionPrincipal
	return &p, nil
}

func (f *fakeSession) Recheck(context.Context, *rbac.Principal) (bool, error) {
	f.rechecks.Add(1)
	return f.recheckOK.Load(), nil
}

// plainSession authenticates like fakeSession but cannot recheck.
type plainSession struct{ f *fakeSession }

func (p plainSession) Authenticate(r *http.Request) (*rbac.Principal, error) {
	return p.f.Authenticate(r)
}

// compositeFixture is a Composite over a real migrated store and a fake session.
type compositeFixture struct {
	st   *store.Store
	clk  *clock
	sess *fakeSession
	c    *auth.Composite
}

func newCompositeFixture(t *testing.T) *compositeFixture {
	t.Helper()
	f := &compositeFixture{st: storetest.New(t), clk: newClock(), sess: &fakeSession{}}
	n := f.clk.now().UnixNano()
	if err := f.st.Q.InsertUser(context.Background(), sqlc.InsertUserParams{
		ID: "owner", Username: "owner", PasswordHash: "x", CreatedAt: n, UpdatedAt: n, PasswordChangedAt: n,
	}); err != nil {
		t.Fatal(err)
	}
	f.c = auth.NewCompositeAuthenticator(auth.NewBearer(f.st, auth.BearerOptions{Now: f.clk.now}), f.sess)
	return f
}

// mint stores a read token for owner and returns the raw value and its ID.
func (f *compositeFixture) mint(t *testing.T, id string) string {
	t.Helper()
	raw, err := auth.NewToken(auth.PrefixPersonal, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	err = f.st.Q.InsertAPIToken(context.Background(), sqlc.InsertAPITokenParams{
		ID: id, OwnerID: "owner", Name: id, Hash: auth.HashToken(raw), Hint: auth.TokenHint(raw),
		Mode: "read", EnvScope: "all", CreatedAt: f.clk.now().UnixNano(), CreatedBy: "owner",
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func (f *compositeFixture) revoke(t *testing.T, id string) {
	t.Helper()
	if _, err := f.st.Write.Exec(`UPDATE api_tokens SET revoked_at = ? WHERE id = ?`, f.clk.now().UnixNano(), id); err != nil {
		t.Fatal(err)
	}
}

// request is a GET carrying the given Authorization values, and a session cookie
// when withCookie is set.
func request(withCookie bool, authz ...string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/api/fleet/summary", nil)
	for _, v := range authz {
		r.Header.Add("Authorization", v)
	}
	if withCookie {
		r.AddCookie(&http.Cookie{Name: "session", Value: "cookie-value"}) //nolint:gosec // G124: a request cookie in a test, not a Set-Cookie
	}
	return r
}

func TestCompositeOneCredential(t *testing.T) {
	f := newCompositeFixture(t)
	tok := f.mint(t, "tok-1")
	tok2 := f.mint(t, "tok-2")
	unknown, err := auth.NewToken(auth.PrefixPersonal, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	bearerWins := []struct {
		name string
		req  *http.Request
	}{
		{"bearer, no cookie", request(false, "Bearer "+tok)},
		{"bearer and a cookie", request(true, "Bearer "+tok)},
		{"scheme in lower case", request(true, "bearer "+tok)},
		{"scheme in upper case", request(true, "BEARER "+tok)},
		{"two spaces before the credential", request(true, "Bearer  "+tok)},
		{"a run of spaces before the credential", request(true, "Bearer      "+tok)},
		{"a tab before the credential", request(true, "Bearer\t"+tok)},
		{"a foreign header beside one TierPlan bearer", request(true, "Basic dTpw", "Bearer "+tok)},
	}
	for _, tc := range bearerWins {
		t.Run(tc.name, func(t *testing.T) {
			before := f.sess.auths.Load()
			p, err := f.c.Authenticate(tc.req)
			if err != nil {
				t.Fatal(err)
			}
			if p == nil || p.Token == nil || p.Token.ID != "tok-1" || p.ID != "owner" {
				t.Fatalf("principal = %+v, want the token's owner with token tok-1", p)
			}
			if len(p.SessionIDHash) != 0 {
				t.Fatal("a bearer principal carries a session hash")
			}
			if got := f.sess.auths.Load(); got != before {
				t.Fatalf("the session authenticator was asked %d time(s), want 0", got-before)
			}
		})
	}

	refusedAlone := []struct {
		name   string
		req    *http.Request
		reason string
	}{
		{"two TierPlan bearers", request(true, "Bearer "+tok, "Bearer "+tok2), auth.ReasonAmbiguousCredential},
		{"the same bearer twice", request(true, "Bearer "+tok, "Bearer "+tok), auth.ReasonAmbiguousCredential},
		{"an unknown token", request(true, "Bearer "+unknown), auth.ReasonUnknownToken},
		{"a malformed token", request(true, "Bearer tpu_short"), auth.ReasonInvalidFormat},
		{"a service marker that is not a token", request(true, "Bearer tps_abc"), auth.ReasonInvalidFormat},
	}
	for _, tc := range refusedAlone {
		t.Run(tc.name+" are refused with no session call", func(t *testing.T) {
			before := f.sess.auths.Load()
			p, err := f.c.Authenticate(tc.req)
			var ref *httpx.AuthRefusal
			if p != nil || !errors.As(err, &ref) || ref.Reason != tc.reason {
				t.Fatalf("Authenticate = %+v, %v, want a refusal with reason %q", p, err, tc.reason)
			}
			if got := f.sess.auths.Load(); got != before {
				t.Fatalf("the session authenticator was asked %d time(s), want 0", got-before)
			}
		})
	}

	t.Run("a revoked token is refused with no session call", func(t *testing.T) {
		revoked := f.mint(t, "tok-revoked")
		f.revoke(t, "tok-revoked")
		before := f.sess.auths.Load()
		p, err := f.c.Authenticate(request(true, "Bearer "+revoked))
		var ref *httpx.AuthRefusal
		if p != nil || !errors.As(err, &ref) || ref.Reason != auth.ReasonTokenRevoked {
			t.Fatalf("Authenticate = %+v, %v, want a token_revoked refusal", p, err)
		}
		if f.sess.auths.Load() != before {
			t.Fatal("a revoked token fell back to the session")
		}
	})

	fallsThrough := []struct {
		name string
		req  *http.Request
	}{
		{"no header", request(true)},
		{"Basic", request(true, "Basic dXNlcjpwYXNz")},
		{"a foreign bearer", request(true, "Bearer eyJhbGciOiJIUzI1NiJ9.e30.sig")},
		{"an empty bearer", request(true, "Bearer ")},
		{"a bare scheme", request(true, "Bearer")},
		{"a marker in the wrong case", request(true, "Bearer TPU_abc")},
		{"only spaces after the scheme", request(true, "Bearer    ")},
		{"a token under another scheme", request(true, "Token "+tok)},
	}
	for _, tc := range fallsThrough {
		t.Run(tc.name+" goes to the session once", func(t *testing.T) {
			before := f.sess.auths.Load()
			p, err := f.c.Authenticate(tc.req)
			if err != nil {
				t.Fatal(err)
			}
			if p == nil || p.ID != sessionPrincipal.ID {
				t.Fatalf("principal = %+v, want the session's", p)
			}
			if got := f.sess.auths.Load() - before; got != 1 {
				t.Fatalf("the session authenticator was asked %d time(s), want 1", got)
			}
		})
	}
}

func TestCompositeRecheckDispatch(t *testing.T) {
	f := newCompositeFixture(t)
	tok := f.mint(t, "tok-live")
	p, err := f.c.Authenticate(request(false, "Bearer "+tok))
	if err != nil || p == nil {
		t.Fatalf("Authenticate = %+v, %v", p, err)
	}
	ctx := context.Background()

	t.Run("a token principal goes to the bearer", func(t *testing.T) {
		f.sess.recheckOK.Store(false) // the session would say no
		ok, err := f.c.Recheck(ctx, p)
		if err != nil || !ok {
			t.Fatalf("Recheck of a live token = %v, %v, want true", ok, err)
		}
		if f.sess.rechecks.Load() != 0 {
			t.Fatal("a token principal reached the session Recheck")
		}
	})

	t.Run("a revoked token is no longer valid", func(t *testing.T) {
		f.sess.recheckOK.Store(true) // the session would say yes
		f.revoke(t, "tok-live")
		ok, err := f.c.Recheck(ctx, p)
		if err != nil || ok {
			t.Fatalf("Recheck of a revoked token = %v, %v, want false", ok, err)
		}
		if f.sess.rechecks.Load() != 0 {
			t.Fatal("a token principal reached the session Recheck")
		}
	})

	t.Run("a token on a session goes to the session", func(t *testing.T) {
		// The shape Phase 39's servertest builds: a token scope on a session's
		// principal. The token ID names no row, so the bearer would say no.
		onSession := &rbac.Principal{
			Type: rbac.PrincipalUser, ID: "session-user", SessionIDHash: []byte("hash"),
			Token: &rbac.TokenScope{ID: "no-such-row", Mode: rbac.TokenModeRead, EnvScope: rbac.TokenEnvsAll},
		}
		before := f.sess.rechecks.Load()
		f.sess.recheckOK.Store(true)
		if ok, err := f.c.Recheck(ctx, onSession); err != nil || !ok {
			t.Fatalf("Recheck = %v, %v, want the session's true", ok, err)
		}
		f.sess.recheckOK.Store(false)
		if ok, err := f.c.Recheck(ctx, onSession); err != nil || ok {
			t.Fatalf("Recheck = %v, %v, want the session's false", ok, err)
		}
		if got := f.sess.rechecks.Load() - before; got != 2 {
			t.Fatalf("the session Recheck ran %d time(s), want 2", got)
		}
	})

	t.Run("a session principal goes to the session", func(t *testing.T) {
		sp := sessionPrincipal
		f.sess.recheckOK.Store(true)
		before := f.sess.rechecks.Load()
		if ok, err := f.c.Recheck(ctx, &sp); err != nil || !ok {
			t.Fatalf("Recheck = %v, %v, want true", ok, err)
		}
		if f.sess.rechecks.Load()-before != 1 {
			t.Fatal("the session Recheck did not run")
		}
	})

	t.Run("a session authenticator that cannot recheck fails closed", func(t *testing.T) {
		c := auth.NewCompositeAuthenticator(auth.NewBearer(f.st, auth.BearerOptions{Now: f.clk.now}), plainSession{f: f.sess})
		sp := sessionPrincipal
		if ok, err := c.Recheck(ctx, &sp); err != nil || ok {
			t.Fatalf("Recheck = %v, %v, want false", ok, err)
		}
	})

	t.Run("a nil principal is false", func(t *testing.T) {
		f.sess.recheckOK.Store(false)
		if ok, err := f.c.Recheck(ctx, nil); err != nil || ok {
			t.Fatalf("Recheck(nil) = %v, %v, want false", ok, err)
		}
	})

	t.Run("a token whose owner is disabled is no longer valid", func(t *testing.T) {
		g := newCompositeFixture(t)
		raw := g.mint(t, "tok-owner")
		gp, err := g.c.Authenticate(request(false, "Bearer "+raw))
		if err != nil || gp == nil {
			t.Fatalf("Authenticate = %+v, %v", gp, err)
		}
		if _, err := g.st.Write.Exec(`UPDATE users SET disabled = 1 WHERE id = 'owner'`); err != nil {
			t.Fatal(err)
		}
		if ok, err := g.c.Recheck(context.Background(), gp); err != nil || ok {
			t.Fatalf("Recheck = %v, %v, want false for a disabled owner", ok, err)
		}
	})

	t.Run("a token that has reached its expiry is no longer valid", func(t *testing.T) {
		g := newCompositeFixture(t)
		raw := g.mint(t, "tok-expiry")
		at := g.clk.now().Add(1).UnixNano()
		if _, err := g.st.Write.Exec(`UPDATE api_tokens SET expires_at = ? WHERE id = 'tok-expiry'`, sql.NullInt64{Int64: at, Valid: true}); err != nil {
			t.Fatal(err)
		}
		gp, err := g.c.Authenticate(request(false, "Bearer "+raw))
		if err != nil || gp == nil {
			t.Fatalf("Authenticate before expiry = %+v, %v", gp, err)
		}
		g.clk.advance(1) // now == expires_at
		if ok, err := g.c.Recheck(context.Background(), gp); err != nil || ok {
			t.Fatalf("Recheck at expires_at = %v, %v, want false", ok, err)
		}
	})
}

// TestCompositeHasNoSharedState is the backstop for the concurrency half of
// TSCP-06: requests that race through one Composite each keep their own
// credential. Run it under -race.
func TestCompositeHasNoSharedState(t *testing.T) {
	f := newCompositeFixture(t)
	const workers = 64
	tokens := make([]string, workers/2)
	for i := range tokens {
		tokens[i] = f.mint(t, fmt.Sprintf("tok-%02d", i))
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if i%2 == 0 {
				id := fmt.Sprintf("tok-%02d", i/2)
				p, err := f.c.Authenticate(request(true, "Bearer "+tokens[i/2]))
				if err != nil || p == nil || p.Token == nil || p.Token.ID != id || len(p.SessionIDHash) != 0 {
					t.Errorf("worker %d: bearer request got %+v, %v, want token %s", i, p, err, id)
				}
				return
			}
			p, err := f.c.Authenticate(request(true))
			if err != nil || p == nil || p.Token != nil || p.ID != sessionPrincipal.ID {
				t.Errorf("worker %d: cookie request got %+v, %v, want the session's principal", i, p, err)
			}
		}()
	}
	close(start)
	wg.Wait()
}

var _ httpx.SessionRechecker = (*auth.Composite)(nil)
