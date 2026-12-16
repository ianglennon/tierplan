// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/server/servertest"
)

// TestBearerRotation: a rotated token's previous secret works for its overlap and
// not a nanosecond longer, always under the token's own state (D-09, D-13).
func TestBearerRotation(t *testing.T) {
	const path = "/api/me"

	t.Run("overlap then stop", func(t *testing.T) {
		s := newBearerServer(t, nil, nil)
		old, id := s.mint(servertest.ArchetypeViewerA, "rotate-overlap", nil)
		until := s.clk.now().Add(time.Hour)
		fresh := s.rotateRow(id, &until)

		for name, tok := range map[string]string{"old": old, "new": fresh} {
			if rec := s.call(bearerCall{Path: path, Token: tok}); rec.Code != http.StatusOK {
				t.Fatalf("%s secret during the overlap: status = %d, want 200; body %s", name, rec.Code, rec.Body)
			}
		}

		s.clk.advance(time.Hour)
		unknown, err := auth.NewToken(auth.PrefixPersonal, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		want := s.call(bearerCall{Path: path, Token: unknown})
		got := s.call(bearerCall{Path: path, Token: old})
		if got.Code != http.StatusUnauthorized || got.Header().Get("WWW-Authenticate") != wantChallenge {
			t.Fatalf("old secret at prev_expires_at: status = %d, want 401; body %s", got.Code, got.Body)
		}
		if !bytes.Equal(got.Body.Bytes(), want.Body.Bytes()) {
			t.Fatalf("the rotated 401 differs from an unknown token's:\n got %s\nwant %s", got.Body, want.Body)
		}
		if rec := s.call(bearerCall{Path: path, Token: fresh}); rec.Code != http.StatusOK {
			t.Fatalf("new secret after the overlap: status = %d, want 200; body %s", rec.Code, rec.Body)
		}
	})

	t.Run("through the route", func(t *testing.T) {
		// Without the server's access service sharing the injected token clock, previousUntil
		// would be wall-clock based and the bearer's comparison (fake clock) would disagree with
		// it (research Pitfall 4): the old secret would never stop in this test.
		s := newBearerServer(t, nil, nil)
		old, id := s.mint(servertest.ArchetypeViewerA, "rotate-route", nil)
		cookie, csrf := servertest.SessionFor(t, s.srv, s.ids[servertest.ArchetypeViewerA])
		start := s.clk.now()
		rec := s.call(bearerCall{Method: http.MethodPost, Path: "/api/me/tokens/" + id + "/rotate", Cookie: cookie, CSRF: csrf, Body: `{"expiresAt":null}`})
		if rec.Code != http.StatusOK {
			t.Fatalf("rotate answered %d, want 200; body %s", rec.Code, rec.Body)
		}
		var got struct {
			Secret        string    `json:"secret"`
			PreviousUntil time.Time `json:"previousUntil"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode rotate response: %v; body %s", err, rec.Body)
		}
		if got.Secret == "" || got.Secret == old {
			t.Fatalf("rotate secret = %q, want a new secret", got.Secret)
		}
		if want := start.Add(time.Hour); !got.PreviousUntil.Equal(want) {
			t.Fatalf("previousUntil = %v, want %v (the injected clock plus one hour)", got.PreviousUntil, want)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", cc)
		}
		for name, tok := range map[string]string{"old": old, "new": got.Secret} {
			if r := s.call(bearerCall{Path: path, Token: tok}); r.Code != http.StatusOK {
				t.Fatalf("%s secret during the overlap: status = %d, want 200; body %s", name, r.Code, r.Body)
			}
		}
		s.clk.advance(time.Hour)
		unknown, err := auth.NewToken(auth.PrefixPersonal, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		want := s.call(bearerCall{Path: path, Token: unknown})
		oldGot := s.call(bearerCall{Path: path, Token: old})
		if oldGot.Code != http.StatusUnauthorized || !bytes.Equal(oldGot.Body.Bytes(), want.Body.Bytes()) {
			t.Fatalf("old secret after the hour: status = %d, body %s; want the unknown token's 401 %s", oldGot.Code, oldGot.Body, want.Body)
		}
		if r := s.call(bearerCall{Path: path, Token: got.Secret}); r.Code != http.StatusOK {
			t.Fatalf("new secret after the hour: status = %d, want 200; body %s", r.Code, r.Body)
		}
	})

	// unknownBody is the 401 body of a token no row matches, the reference every refusal must equal.
	unknownBody := func(t *testing.T, s *bearerServer) []byte {
		t.Helper()
		unknown, err := auth.NewToken(auth.PrefixPersonal, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return s.call(bearerCall{Path: path, Token: unknown}).Body.Bytes()
	}
	// refused asserts the 401 is byte-identical to an unknown token's and the newest refusal row says reason.
	refused := func(t *testing.T, s *bearerServer, raw, reason string) {
		t.Helper()
		want := unknownBody(t, s)
		before := s.refusalRow()
		rec := s.call(bearerCall{Path: path, Token: raw})
		if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") != wantChallenge {
			t.Fatalf("status = %d, want 401; body %s", rec.Code, rec.Body)
		}
		if !bytes.Equal(rec.Body.Bytes(), want) {
			t.Fatalf("the 401 differs from an unknown token's:\n got %s\nwant %s", rec.Body, want)
		}
		after := s.refusalRow()
		if after.count != before.count+1 || after.reason != reason || after.actorType != "anonymous" {
			t.Fatalf("refusal rows %d to %d, newest reason %q actor %q; want one more with %q anonymous",
				before.count, after.count, after.reason, after.actorType, reason)
		}
	}
	ok := func(t *testing.T, s *bearerServer, raw, what string) {
		t.Helper()
		if rec := s.call(bearerCall{Path: path, Token: raw}); rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200; body %s", what, rec.Code, rec.Body)
		}
	}

	t.Run("boundary", func(t *testing.T) {
		s := newBearerServer(t, nil, nil)
		old, id := s.mint(servertest.ArchetypeViewerA, "rotate-edge", nil)
		until := s.clk.now().Add(time.Hour)
		s.rotateRow(id, &until)
		s.clk.advance(time.Hour - time.Nanosecond)
		ok(t, s, old, "one nanosecond before prev_expires_at")
		s.clk.advance(time.Nanosecond)
		refused(t, s, old, auth.ReasonTokenRotated)
	})

	t.Run("rotated reason spends the failure budget", func(t *testing.T) {
		s := newBearerServer(t, nil, nil)
		old, id := s.mint(servertest.ArchetypeViewerA, "rotate-budget", nil)
		until := s.clk.now().Add(time.Hour)
		fresh := s.rotateRow(id, &until)
		s.clk.advance(time.Hour)
		const addr = "[2001:db8:90::1]:40000"
		for i := 1; i <= 10; i++ {
			if got := s.call(bearerCall{Path: path, Token: old, Addr: addr}).Code; got != http.StatusUnauthorized {
				t.Fatalf("refusal %d answered %d, want 401", i, got)
			}
		}
		// The address is out of budget: even the valid secret is answered 429 from it.
		if got := s.call(bearerCall{Path: path, Token: fresh, Addr: addr}).Code; got != http.StatusTooManyRequests {
			t.Fatalf("after ten rotated refusals: status = %d, want 429", got)
		}
	})

	t.Run("revoke kills both", func(t *testing.T) {
		s := newBearerServer(t, nil, nil)
		old, id := s.mint(servertest.ArchetypeViewerA, "rotate-revoke", nil)
		until := s.clk.now().Add(time.Hour)
		fresh := s.rotateRow(id, &until)
		cookie, csrf := servertest.SessionFor(t, s.srv, s.ids[servertest.ArchetypeViewerA])
		if rec := s.call(bearerCall{Method: http.MethodDelete, Path: "/api/me/tokens/" + id, Cookie: cookie, CSRF: csrf}); rec.Code != http.StatusNoContent {
			t.Fatalf("revoke answered %d, want 204; body %s", rec.Code, rec.Body)
		}
		refused(t, s, old, auth.ReasonTokenRevoked)
		refused(t, s, fresh, auth.ReasonTokenRevoked)
	})

	t.Run("expiry kills both", func(t *testing.T) {
		s := newBearerServer(t, nil, nil)
		exp := s.clk.now().Add(30 * time.Minute)
		old, id := s.mint(servertest.ArchetypeViewerA, "rotate-expiry", &exp)
		until := s.clk.now().Add(time.Hour)
		fresh := s.rotateRow(id, &until)
		s.clk.advance(30*time.Minute - time.Nanosecond)
		ok(t, s, old, "old secret just before expires_at")
		ok(t, s, fresh, "new secret just before expires_at")
		s.clk.advance(time.Nanosecond)
		refused(t, s, old, auth.ReasonTokenExpired)
		refused(t, s, fresh, auth.ReasonTokenExpired)
	})

	t.Run("stop now", func(t *testing.T) {
		s := newBearerServer(t, nil, nil)
		old, id := s.mint(servertest.ArchetypeViewerA, "rotate-stop", nil)
		fresh := s.rotateRow(id, nil)
		refused(t, s, old, auth.ReasonUnknownToken)
		ok(t, s, fresh, "new secret after a stop-now rotation")
	})

	t.Run("rotate twice", func(t *testing.T) {
		s := newBearerServer(t, nil, nil)
		a, id := s.mint(servertest.ArchetypeViewerA, "rotate-twice", nil)
		until := s.clk.now().Add(time.Hour)
		b := s.rotateRow(id, &until)
		c := s.rotateRow(id, &until)
		ok(t, s, c, "the current secret")
		ok(t, s, b, "the previous secret")
		// Only one previous hash is stored (D-09), so nothing identifies A any more: it is unknown, not rotated.
		refused(t, s, a, auth.ReasonUnknownToken)
	})

	t.Run("previous use audited", func(t *testing.T) {
		s := newBearerServer(t, nil, nil)
		old, id := s.mint(servertest.ArchetypeViewerA, "rotate-audit", nil)
		until := s.clk.now().Add(time.Hour)
		fresh := s.rotateRow(id, &until)
		const addr = "192.0.2.20:40000"
		use := func(raw string) {
			t.Helper()
			if rec := s.call(bearerCall{Path: path, Token: raw, Addr: addr}); rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body)
			}
		}
		use(fresh)
		s.clk.advance(time.Minute)
		use(old)
		s.clk.advance(time.Minute)
		use(old)
		rows := s.auditRows("token.used")
		if len(rows) != 2 {
			t.Fatalf("token.used rows = %d, want 2 (one per secret in its own window)", len(rows))
		}
		if rows[0].details["previous"] != "" {
			t.Errorf("the current secret's row has previous = %q, want none", rows[0].details["previous"])
		}
		if rows[1].details["previous"] != "true" || rows[1].targetID != id || rows[1].details["credential_id"] != id {
			t.Errorf("the previous secret's row = %+v, want previous=true on token %s", rows[1], id)
		}
		// Both feed the one last_used_at: the later use was the old secret's.
		s.flushUsage()
		if r := s.usageRow(id); !r.at.Valid || r.at.Int64 != s.clk.now().UnixNano() || r.ip != "192.0.2.20" {
			t.Errorf("last_used = %+v, want the later use from 192.0.2.20", r)
		}
	})

	t.Run("switch and owner", func(t *testing.T) {
		s := newBearerServer(t, nil, nil)
		old, id := s.mint(servertest.ArchetypeViewerA, "rotate-switch", nil)
		until := s.clk.now().Add(time.Hour)
		fresh := s.rotateRow(id, &until)

		if got := s.putSwitch(false); got != http.StatusOK {
			t.Fatalf("PUT off answered %d, want 200", got)
		}
		for name, tok := range map[string]string{"old": old, "new": fresh} {
			rec := s.call(bearerCall{Path: path, Token: tok})
			if rec.Code != http.StatusForbidden || problemTypeOf(rec.Body.Bytes()) != "api_tokens_disabled" {
				t.Fatalf("%s secret with the switch off: status = %d, body %s; want 403 api_tokens_disabled", name, rec.Code, rec.Body)
			}
		}
		if got := s.putSwitch(true); got != http.StatusOK {
			t.Fatalf("PUT on answered %d, want 200", got)
		}

		cookie, csrf := servertest.SessionFor(t, s.srv, s.ids[servertest.ArchetypeInstanceAdmin])
		owner := s.ids[servertest.ArchetypeViewerA]
		if rec := s.call(bearerCall{Method: http.MethodPost, Path: "/api/users/" + owner + "/disable", Cookie: cookie, CSRF: csrf}); rec.Code != http.StatusOK && rec.Code != http.StatusNoContent {
			t.Fatalf("disable answered %d; body %s", rec.Code, rec.Body)
		}
		refused(t, s, old, auth.ReasonOwnerDisabled)
		refused(t, s, fresh, auth.ReasonOwnerDisabled)
	})

	t.Run("scope survives", func(t *testing.T) {
		s := newBearerServer(t, nil, nil)
		old, id := s.mintScoped(servertest.ArchetypeOperatorA, "rotate-scope", "write", "listed", []string{envA}, nil)
		until := s.clk.now().Add(time.Hour)
		fresh := s.rotateRow(id, &until)
		for name, tok := range map[string]string{"old": old, "new": fresh} {
			// Write mode and environment A: the policy lets a write route through.
			rec := s.call(bearerCall{Method: http.MethodPost, Path: scalePath(envA), Token: tok, Body: scaleBody})
			if rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden || tokenCodes[problemTypeOf(rec.Body.Bytes())] {
				t.Fatalf("%s secret on its environment: status = %d, body %s; want the gate to let it through", name, rec.Code, rec.Body)
			}
			// The environment list is the row's: B is not in it.
			rec = s.call(bearerCall{Method: http.MethodPost, Path: scalePath(envB), Token: tok, Body: scaleBody})
			if rec.Code != http.StatusNotFound || problemTypeOf(rec.Body.Bytes()) != "environment_not_found" {
				t.Fatalf("%s secret on another environment: status = %d, body %s; want 404 environment_not_found", name, rec.Code, rec.Body)
			}
		}
	})

	t.Run("stream rechecked by secret", func(t *testing.T) {
		// A stream is rechecked by token ID and by the secret it was opened with (WR-01). The recheck is
		// driven on the principals of streams opened with each secret, against the server's own store and
		// the injected clock. No sleeps: time moves only when the test moves it.
		newStreams := func(t *testing.T) (*bearerServer, func(raw string) *rbac.Principal, func(p *rbac.Principal, want bool, when string)) {
			t.Helper()
			s := newBearerServer(t, nil, nil)
			b := auth.NewBearer(s.srv.Store(), auth.BearerOptions{Now: s.clk.now})
			open := func(raw string) *rbac.Principal {
				t.Helper()
				r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
				p, err := b.Authenticate(r, raw)
				if err != nil || p == nil || p.Token == nil {
					t.Fatalf("open a stream: %+v, %v", p, err)
				}
				return p
			}
			live := func(p *rbac.Principal, want bool, when string) {
				t.Helper()
				got, err := b.Recheck(t.Context(), p)
				if err != nil || got != want {
					t.Fatalf("recheck %s = %v, %v; want %v", when, got, err, want)
				}
			}
			return s, open, live
		}

		t.Run("overlap ends", func(t *testing.T) {
			s, open, live := newStreams(t)
			old, id := s.mint(servertest.ArchetypeViewerA, "rotate-stream", nil)
			openedBefore := open(old)
			until := s.clk.now().Add(time.Hour)
			fresh := s.rotateRow(id, &until)
			openedOnOld := open(old)
			openedOnNew := open(fresh)
			streams := map[string]*rbac.Principal{"opened before the rotation": openedBefore, "opened on the old secret": openedOnOld}
			for name, p := range streams {
				live(p, true, name+" during the overlap")
			}
			live(openedOnNew, true, "new secret during the overlap")
			s.clk.advance(time.Hour - time.Nanosecond)
			for name, p := range streams {
				live(p, true, name+" one nanosecond before the overlap ends")
			}
			s.clk.advance(time.Nanosecond)
			for name, p := range streams {
				live(p, false, name+" at the first recheck after the overlap")
			}
			live(openedOnNew, true, "new secret after the overlap")
			if _, err := s.srv.Store().Write.Exec(`UPDATE api_tokens SET revoked_at = ? WHERE id = ?`, s.clk.now().UnixNano(), id); err != nil {
				t.Fatal(err)
			}
			live(openedOnNew, false, "new secret after the revoke")
		})

		t.Run("stop now", func(t *testing.T) {
			s, open, live := newStreams(t)
			old, id := s.mint(servertest.ArchetypeViewerA, "rotate-stream-stop", nil)
			openedOnOld := open(old)
			live(openedOnOld, true, "before the rotation")
			fresh := s.rotateRow(id, nil)
			openedOnNew := open(fresh)
			live(openedOnOld, false, "old secret at the first recheck after a stop-now rotation")
			live(openedOnNew, true, "new secret after a stop-now rotation")
		})

		t.Run("later rotation", func(t *testing.T) {
			s, open, live := newStreams(t)
			a, id := s.mint(servertest.ArchetypeViewerA, "rotate-stream-twice", nil)
			until := s.clk.now().Add(time.Hour)
			b := s.rotateRow(id, &until)
			openedOnA, openedOnB := open(a), open(b)
			live(openedOnA, true, "first secret during the first overlap")
			c := s.rotateRow(id, &until)
			openedOnC := open(c)
			// Only the current and the one before it ever work (D-09): the first secret is gone at once.
			live(openedOnA, false, "first secret after the second rotation")
			live(openedOnB, true, "second secret, now the previous one, inside its overlap")
			live(openedOnC, true, "third secret")
			s.clk.advance(time.Hour)
			live(openedOnB, false, "second secret after its overlap")
			live(openedOnC, true, "third secret after the overlap")
		})

		t.Run("a principal with no secret is refused", func(t *testing.T) {
			s, open, live := newStreams(t)
			raw, _ := s.mint(servertest.ArchetypeViewerA, "rotate-stream-nosecret", nil)
			p := open(raw)
			bare := *p
			bare.TokenSecretHash = nil
			live(p, true, "with the secret's hash")
			live(&bare, false, "with no secret's hash (fail closed)")
		})
	})
}
