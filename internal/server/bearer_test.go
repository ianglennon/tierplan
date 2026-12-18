// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/pflag"

	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/server"
	"github.com/ianglennon/tierplan/internal/server/servertest"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// bearerClock is the token clock of a bearerServer: a fixed instant that only
// advance moves, so no test waits for a token to expire. The Phase 40 bearer
// tests share it.
type bearerClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *bearerClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *bearerClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// bearerServer is the one bearer request harness of package server_test: the real
// server built with the injected token clock and the archetypes seeded over
// environments A and B. The Phase 40 bearer tests (plans 40-04 to 40-16) share it
// by name and never define a harness of their own.
type bearerServer struct {
	t   *testing.T
	srv *server.Server
	h   http.Handler
	clk *bearerClock
	ids map[servertest.Archetype]string
	// seq gives every request an address of its own, so the throttle on refusals
	// never folds one row into a summary.
	seq atomic.Int64
}

// newBearerServer builds the real server over a fresh data directory, merged with
// env, with the token clock injected. A nil log discards the server's log.
func newBearerServer(t *testing.T, env map[string]string, log *slog.Logger) *bearerServer {
	t.Helper()
	clk := &bearerClock{t: time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)}
	vars := map[string]string{"TIERPLAN_DATA_DIR": t.TempDir() + "/data"}
	for k, v := range env {
		vars[k] = v
	}
	s := buildBearerServer(t, vars, log, clk)
	s.ids = servertest.SeedArchetypes(t, s.srv.Store(), envA, envB)
	return s
}

// buildBearerServer is newBearerServer without the data directory and without the
// seeding: the real server over the data directory vars name, with the given token
// clock injected, and no users or environments added. A test that builds a second
// server over a directory that already holds them (a restore) uses it, and sets ids
// itself. A nil log discards the server's log.
func buildBearerServer(t *testing.T, vars map[string]string, log *slog.Logger, clk *bearerClock) *bearerServer {
	t.Helper()
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	fl := pflag.NewFlagSet("bearer", pflag.ContinueOnError)
	config.BindFlags(fl)
	cfg, err := config.Load(fl, func(k string) string { return vars[k] }, os.ReadFile)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := server.Build(context.Background(), cfg, log, server.WithTokenClock(clk.now))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return &bearerServer{t: t, srv: srv, h: srv.Handler(), clk: clk}
}

// mint stores a read-only, all-environments personal token for the archetype's
// user and returns the raw value and the token's ID. Only the hash and the hint
// reach the table. A nil expiresAt means the token never expires.
func (s *bearerServer) mint(a servertest.Archetype, name string, expiresAt *time.Time) (raw, id string) {
	s.t.Helper()
	return s.mintScoped(a, name, "read", "all", nil, expiresAt)
}

// mintScoped stores a personal token of the given mode ("read" or "write") and
// environment scope ("all" or "listed") for the archetype's user and returns the
// raw value and the token's ID. A listed token gets one api_token_envs row per
// envIDs entry; a listed token with no envIDs holds nothing. The Phase 41 server
// tests mint through it by name.
func (s *bearerServer) mintScoped(a servertest.Archetype, name, mode, envScope string, envIDs []string, expiresAt *time.Time) (raw, id string) {
	s.t.Helper()
	raw, err := auth.NewToken(auth.PrefixPersonal, rand.Reader)
	if err != nil {
		s.t.Fatal(err)
	}
	id = uuid.Must(uuid.NewV7()).String()
	var exp sql.NullInt64
	if expiresAt != nil {
		exp = sql.NullInt64{Int64: expiresAt.UTC().UnixNano(), Valid: true}
	}
	owner := s.ids[a]
	err = s.srv.Store().Q.InsertAPIToken(context.Background(), sqlc.InsertAPITokenParams{
		ID:        id,
		OwnerID:   owner,
		Name:      name,
		Hash:      auth.HashToken(raw),
		Hint:      auth.TokenHint(raw),
		Mode:      mode,
		EnvScope:  envScope,
		CreatedAt: s.clk.now().UnixNano(),
		CreatedBy: owner,
		ExpiresAt: exp,
	})
	if err != nil {
		s.t.Fatal(err)
	}
	for _, envID := range envIDs {
		if err := s.srv.Store().Q.InsertAPITokenEnv(context.Background(), sqlc.InsertAPITokenEnvParams{TokenID: id, EnvID: envID}); err != nil {
			s.t.Fatal(err)
		}
	}
	return raw, id
}

// rotateRow rotates the token id the way the rotate service does (D-09), without the
// service: a new secret becomes the current one and the old hash and hint move to
// prev_hash and prev_hint, working until prevUntil. A nil prevUntil is the stop-now
// shape: no previous secret is kept. It returns the new raw secret. A second call
// replaces the previous secret again, so only the current and the one before it work.
func (s *bearerServer) rotateRow(id string, prevUntil *time.Time) (raw string) {
	s.t.Helper()
	raw, err := auth.NewToken(auth.PrefixPersonal, rand.Reader)
	if err != nil {
		s.t.Fatal(err)
	}
	var until sql.NullInt64
	if prevUntil != nil {
		until = sql.NullInt64{Int64: prevUntil.UTC().UnixNano(), Valid: true}
	}
	// A nil prevUntil clears prev_hash and prev_hint too: nothing is left to work.
	_, err = s.srv.Store().Write.ExecContext(context.Background(), `UPDATE api_tokens
SET prev_hash = CASE WHEN ?1 IS NULL THEN NULL ELSE hash END,
    prev_hint = CASE WHEN ?1 IS NULL THEN NULL ELSE hint END,
    prev_expires_at = ?1,
    hash = ?2, hint = ?3
WHERE id = ?4`, until, auth.HashToken(raw), auth.TokenHint(raw), id)
	if err != nil {
		s.t.Fatal(err)
	}
	return raw
}

// bearerCall is one request of the bearer tests. Token is sent as
// "Authorization: Bearer <Token>"; every Auth value is sent as an Authorization
// header of its own, so a test can send several or a foreign scheme. Addr is the
// peer address, a fresh one when empty. A non-GET request carries Origin (the
// harness origin when empty) and a JSON Body ("{}" when empty).
type bearerCall struct {
	Method, Path, Token, Origin, Body, Addr string
	// Forwarded is sent as X-Forwarded-For.
	Forwarded string
	Auth      []string
	Cookie    *http.Cookie
	CSRF      string
}

// call serves the request through the real handler. It puts environments A and B
// and their grants back first, like the other server harnesses, and ends a
// stream at its first flush so no timer decides anything.
func (s *bearerServer) call(c bearerCall) *httptest.ResponseRecorder {
	s.t.Helper()
	servertest.EnsureEnvironments(s.t, s.srv.Store(), envA, envB)
	servertest.EnsureGrants(s.t, s.srv.Store(), envA, envB)
	ctx, cancel := context.WithCancel(testsupport.Context(s.t))
	defer cancel()

	method := c.Method
	if method == "" {
		method = http.MethodGet
	}
	body := ""
	if method != http.MethodGet && method != http.MethodDelete {
		if body = c.Body; body == "" {
			body = "{}"
		}
	}
	req := httptest.NewRequestWithContext(ctx, method, c.Path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "bearer-test")
	req.RemoteAddr = c.Addr
	if req.RemoteAddr == "" {
		req.RemoteAddr = fmt.Sprintf("[2001:db8:8:%x::1]:40000", s.seq.Add(1))
	}
	if method != http.MethodGet {
		req.Header.Set("Origin", requestOrigin)
		if c.Origin != "" {
			req.Header.Set("Origin", c.Origin)
		}
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	for _, v := range c.Auth {
		req.Header.Add("Authorization", v)
	}
	if c.Forwarded != "" {
		req.Header.Set("X-Forwarded-For", c.Forwarded)
	}
	if c.Cookie != nil {
		req.AddCookie(c.Cookie)
	}
	if c.CSRF != "" {
		req.Header.Set("X-CSRF-Token", c.CSRF)
	}
	rec := &flushEnds{ResponseRecorder: httptest.NewRecorder(), end: cancel}
	s.h.ServeHTTP(rec, req)
	return rec.ResponseRecorder
}

// cookieFor opens a fresh session of the archetype and returns its cookie.
func (s *bearerServer) cookieFor(a servertest.Archetype) *http.Cookie {
	s.t.Helper()
	cookie, _ := servertest.SessionFor(s.t, s.srv, s.ids[a])
	return cookie
}

// meUserID decodes the user ID GET /api/me answered with.
func meUserID(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode /api/me: %v", err)
	}
	return body.User.ID
}

// TestBearerFleetSummary is the tracer of Phase 40: a personal token reads
// GET /api/fleet/summary as its owner, and the composite authenticator judges one
// credential per request (D-02, D-03).
func TestBearerFleetSummary(t *testing.T) {
	s := newBearerServer(t, nil, nil)
	viewer := s.ids[servertest.ArchetypeViewerAll]
	admin := s.ids[servertest.ArchetypeInstanceAdmin]

	t.Run("valid token reads the fleet summary", func(t *testing.T) {
		raw, _ := s.mint(servertest.ArchetypeViewerAll, "ci", nil)
		rec := s.call(bearerCall{Path: "/api/fleet/summary", Token: raw})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body)
		}
		var body struct {
			ReadAt string `json:"readAt"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.ReadAt == "" {
			t.Fatalf("body has no readAt (err %v)", err)
		}
	})

	t.Run("cookie and bearer: the token alone", func(t *testing.T) {
		raw, _ := s.mint(servertest.ArchetypeViewerAll, "both", nil)
		rec := s.call(bearerCall{Path: "/api/me", Token: raw, Cookie: s.cookieFor(servertest.ArchetypeInstanceAdmin)})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body)
		}
		if got := meUserID(t, rec); got != viewer {
			t.Fatalf("answered as %q, want the token's owner %q (the cookie must be ignored)", got, viewer)
		}
	})

	t.Run("basic auth falls through to the cookie", func(t *testing.T) {
		rec := s.call(bearerCall{Path: "/api/me", Auth: []string{"Basic dXNlcjpwYXNz"}, Cookie: s.cookieFor(servertest.ArchetypeInstanceAdmin)})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body)
		}
		if got := meUserID(t, rec); got != admin {
			t.Fatalf("answered as %q, want the cookie's user %q", got, admin)
		}
	})

	t.Run("foreign bearer falls through", func(t *testing.T) {
		rec := s.call(bearerCall{Path: "/api/me", Auth: []string{"Bearer eyJhbGciOiJIUzI1NiJ9.e30.x"}, Cookie: s.cookieFor(servertest.ArchetypeInstanceAdmin)})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body)
		}
		if got := meUserID(t, rec); got != admin {
			t.Fatalf("answered as %q, want the cookie's user %q", got, admin)
		}
	})

	t.Run("unknown token never uses the cookie", func(t *testing.T) {
		unknown, err := auth.NewToken(auth.PrefixPersonal, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		rec := s.call(bearerCall{Path: "/api/fleet/summary", Token: unknown, Cookie: s.cookieFor(servertest.ArchetypeInstanceAdmin)})
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401; body %s", rec.Code, rec.Body)
		}
	})

	t.Run("expired at the boundary", func(t *testing.T) {
		at := s.clk.now()
		raw, _ := s.mint(servertest.ArchetypeViewerAll, "edge", &at)
		rec := s.call(bearerCall{Path: "/api/fleet/summary", Token: raw})
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d at expires_at == now, want 401; body %s", rec.Code, rec.Body)
		}
	})
}
