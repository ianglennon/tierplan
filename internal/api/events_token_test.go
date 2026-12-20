// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/access"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// An open stream does not outlive the token that opened it (plan 40-16, TOK-04, TSCP-01, D-08 to
// D-11, AM-06). The fixture authenticates through the composite, so a bearer stream is rechecked
// by Bearer.Recheck on every heartbeat, exactly as the server does.

// openSSEBearer is openSSE for a request that carries a personal token instead of a session cookie.
func openSSEBearer(t *testing.T, f *authFixture, path, secret, lastEventID string) *sseConn {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
	req.Header.Set("User-Agent", authUA)
	req.Header.Set("Authorization", "Bearer "+secret)
	req.RemoteAddr = authIP + ":40000"
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}
	c := &sseConn{
		t: t, cancel: cancel, done: make(chan struct{}), header: http.Header{},
		started: make(chan struct{}), frames: make(chan frame, 1024), body: make(chan string),
	}
	go func() {
		defer close(c.done)
		f.h.ServeHTTP(c, req)
	}()
	go c.parse()
	t.Cleanup(func() { c.close() })
	select {
	case <-c.started:
	case <-c.done:
		// a refusal that wrote nothing
	case <-testsupport.Context(t).Done():
		t.Fatal("the stream route never answered")
	}
	return c
}

// tokenActor is the audit actor of a user the fixture added.
func tokenActor(name string) audit.Actor {
	return audit.Actor{Type: audit.ActorUser, ID: "id-" + name, Name: name}
}

// mintToken makes a token for the named user through the access service and returns its ID and secret.
func mintToken(t *testing.T, f *authFixture, owner string, expires *time.Time) (id, secret string) {
	t.Helper()
	info, secret, err := f.access.CreateToken(context.Background(), tokenActor(owner), "id-"+owner, access.CreateTokenInput{Name: "stream", ExpiresAt: expires})
	if err != nil {
		t.Fatalf("create token for %s: %v", owner, err)
	}
	return info.ID, secret
}

// openTokenStream opens the environment event stream with secret and requires it to be a live 200.
func openTokenStream(t *testing.T, f *eventsFix, secret string) *sseConn {
	t.Helper()
	c := openSSEBearer(t, f.authFixture, f.streamPath(), secret, "")
	if c.status0() != http.StatusOK {
		t.Fatalf("the token's event stream = %d, want 200", c.status0())
	}
	return c
}

func TestEventStreamEndsForAToken(t *testing.T) {
	t.Parallel()
	const beat = 20 * time.Millisecond

	t.Run("revoked", func(t *testing.T) {
		f := newEventsFix(t, dockertest.FakeConfig{}, beat, 0)
		id, secret := mintToken(t, f.authFixture, "admin", nil)
		c := openTokenStream(t, f, secret)
		if err := f.access.RevokeToken(context.Background(), tokenActor("admin"), "id-admin", id); err != nil {
			t.Fatal(err)
		}
		c.endsWithinBeats(t, 1, "the token was revoked")

		// A reconnect with the same token is refused as any unknown token is.
		rec := f.call(t, authReq{method: http.MethodGet, path: f.streamPath(), headers: map[string]string{"Authorization": "Bearer " + secret}})
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("reconnect with a revoked token = %d, want 401: %s", rec.Code, rec.Body)
		}
	})
	t.Run("revoked by an admin", func(t *testing.T) {
		f := newEventsFix(t, dockertest.FakeConfig{}, beat, 0)
		f.addUser(t, "second", true)
		id, secret := mintToken(t, f.authFixture, "second", nil)
		c := openTokenStream(t, f, secret)
		if err := f.access.AdminRevokeToken(context.Background(), tokenActor("admin"), id); err != nil {
			t.Fatal(err)
		}
		c.endsWithinBeats(t, 1, "an admin revoked the token")

		rec := f.call(t, authReq{method: http.MethodGet, path: f.streamPath(), headers: map[string]string{"Authorization": "Bearer " + secret}})
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("reconnect with a token an admin revoked = %d, want 401: %s", rec.Code, rec.Body)
		}
	})
	t.Run("expired", func(t *testing.T) {
		f := newEventsFix(t, dockertest.FakeConfig{}, beat, 0)
		expires := f.clk.now().Add(time.Hour)
		_, secret := mintToken(t, f.authFixture, "admin", &expires)
		c := openTokenStream(t, f, secret)
		// Age the row rather than the shared fake clock, which the stream's goroutine reads (a write
		// from here would be a data race): the token expired an hour ago, as far as every read can tell.
		if _, err := f.st.Write.Exec(`UPDATE api_tokens SET expires_at = expires_at - ?`, int64(2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		c.endsWithinBeats(t, 1, "the token expired")
	})

	t.Run("owner disabled", func(t *testing.T) {
		f := newEventsFix(t, dockertest.FakeConfig{}, beat, 0)
		f.addUser(t, "second", true)
		_, secret := mintToken(t, f.authFixture, "second", nil)
		c := openTokenStream(t, f, secret)
		if _, err := f.st.Write.Exec(`UPDATE users SET disabled = 1 WHERE id = 'id-second'`); err != nil {
			t.Fatal(err)
		}
		c.endsWithinBeats(t, 1, "the owner was disabled")
	})

	t.Run("owner deleted", func(t *testing.T) {
		f := newEventsFix(t, dockertest.FakeConfig{}, beat, 0)
		f.addUser(t, "second", true)
		_, secret := mintToken(t, f.authFixture, "second", nil)
		c := openTokenStream(t, f, secret)
		if err := f.access.DeleteUser(context.Background(), tokenActor("admin"), "id-second"); err != nil {
			t.Fatal(err)
		}
		c.endsWithinBeats(t, 1, "the owner was deleted")
	})

	t.Run("owner loses the environment", func(t *testing.T) {
		f := newEventsFix(t, dockertest.FakeConfig{}, beat, 0)
		f.addUser(t, "viewer", false)
		f.addEnvRole(t, "viewer", f.env.ID, "viewer")
		_, secret := mintToken(t, f.authFixture, "viewer", nil)
		c := openTokenStream(t, f, secret)
		if _, err := f.st.Write.Exec(`DELETE FROM role_assignments WHERE principal_id = 'id-viewer'`); err != nil {
			t.Fatal(err)
		}
		c.endsWithinBeats(t, 1, "the owner's grant on the environment was removed")

		// The token row is untouched: only what the owner may read changed.
		var revoked *int64
		if err := f.st.Read.QueryRow(`SELECT revoked_at FROM api_tokens WHERE owner_id = 'id-viewer'`).Scan(&revoked); err != nil {
			t.Fatal(err)
		}
		if revoked != nil {
			t.Fatal("losing the environment revoked the token; it only narrows it")
		}
	})

	t.Run("switch off", func(t *testing.T) {
		f := newEventsFix(t, dockertest.FakeConfig{}, beat, 0)
		_, secret := mintToken(t, f.authFixture, "admin", nil)
		c := openTokenStream(t, f, secret)
		f.inst.ApplyAPITokens(false)
		c.endsWithinBeats(t, 1, "the API token switch was turned off")

		rec := f.call(t, authReq{method: http.MethodGet, path: f.streamPath(), headers: map[string]string{"Authorization": "Bearer " + secret}})
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "api_tokens_disabled") {
			t.Fatalf("reconnect with the switch off = %d %s, want 403 api_tokens_disabled", rec.Code, rec.Body)
		}
	})

	t.Run("nothing changes", func(t *testing.T) {
		f := newEventsFix(t, dockertest.FakeConfig{}, beat, 0)
		_, secret := mintToken(t, f.authFixture, "admin", nil)
		c := openTokenStream(t, f, secret)
		beats := 0
		ctx := testsupport.Context(t)
		for beats < 3 {
			select {
			case fr, ok := <-c.frames:
				if !ok {
					t.Fatalf("the stream ended after %d heartbeats although nothing changed", beats)
				}
				if fr.comment == "heartbeat" {
					beats++
				}
			case <-ctx.Done():
				t.Fatalf("only %d heartbeats arrived", beats)
			}
		}
		select {
		case <-c.done:
			t.Fatal("the token's stream ended while nothing changed")
		default:
		}
	})

	t.Run("log stream refused", func(t *testing.T) {
		// AM-06: a token cannot hold a log stream. Logs are never for tokens (Phase 39 D-07), so the
		// gate answers before any handler and no stream opens, whatever the container.
		f := newEventsFix(t, dockertest.FakeConfig{}, beat, 0)
		_, secret := mintToken(t, f.authFixture, "admin", nil)
		path := "/api/env/" + f.env.ID + "/containers/any-container/logs/stream"
		c := openSSEBearer(t, f.authFixture, path, secret, "")
		// The status is set before the problem body is written, so let the refused request
		// finish before reading its body: a loaded run can look in between.
		c.awaitEnd(t, "the refused log stream was answered")
		if got := c.status0(); got != http.StatusForbidden {
			t.Fatalf("a token on a log stream = %d, want 403", got)
		}
		if body := c.bodyString(); !strings.Contains(body, "token_not_permitted") {
			t.Fatalf("a token on a log stream was answered %q, want token_not_permitted", body)
		}
	})
}

// awaitHeartbeats reads the stream until n more heartbeats have arrived and fails when it ends first.
// A heartbeat is written after the tick's recheck of the caller (httpx.StillAuthorized), so n
// heartbeats after a change prove the stream was rechecked n times and kept.
func (c *sseConn) awaitHeartbeats(t *testing.T, n int, why string) {
	t.Helper()
	ctx := testsupport.Context(t)
	for beats := 0; beats < n; {
		select {
		case fr, ok := <-c.frames:
			if !ok {
				t.Fatalf("the stream ended while waiting for heartbeats %s", why)
			}
			if fr.comment == "heartbeat" {
				beats++
			}
		case <-ctx.Done():
			t.Fatalf("only %d of %d heartbeats arrived %s", beats, n, why)
		}
	}
	select {
	case <-c.done:
		t.Fatalf("the stream ended %s", why)
	default:
	}
}

// A write token's open stream is a Read route and stays open when the writes switch goes off (plan
// 41-17, D-15, ROADMAP criterion 5 "in open streams too"): only a Write route is refused. The case of
// a stream on a Write route is proven at the httpx seam in plan 41-02.
func TestEventStreamStaysOpenWhenWritesGoOff(t *testing.T) {
	t.Parallel()
	const beat = 20 * time.Millisecond
	f := newEventsFix(t, dockertest.FakeConfig{}, beat, 0)
	_, secret := mintModeToken(t, f.authFixture, "admin", "write")
	c := openTokenStream(t, f, secret)
	c.awaitHeartbeats(t, 1, "before the switch changed")

	f.inst.ApplyAPITokenWrites(false)
	// The switch took: the same token is refused on a Write route, and the refusal names the switch.
	rec := f.bearerDo(t, secret, http.MethodPost, "/api/pulls/nope/cancel", "")
	if rec.Code != http.StatusForbidden || problemType(t, rec) != "api_writes_disabled" {
		t.Fatalf("a write token on a Write route with writes off = %d %s, want 403 api_writes_disabled", rec.Code, rec.Body)
	}
	c.awaitHeartbeats(t, 3, "after the writes went off")

	// A new stream of the same token opens too: reading is not a write.
	second := openTokenStream(t, f, secret)
	second.awaitHeartbeats(t, 1, "of a stream opened with writes off")

	// Turning the writes back on changes nothing for the open stream either.
	f.inst.ApplyAPITokenWrites(true)
	c.awaitHeartbeats(t, 2, "after the writes came back")
}

// An open stream is rechecked by token and by the secret that opened it (plan 41-17, D-09, WR-01). A
// rotation does not end a stream, and neither does the overlap while it runs. A stream opened with the
// old secret ends at its first recheck after the overlap; a stream opened with the new secret keeps
// running until the token is revoked.
func TestEventStreamAfterRotation(t *testing.T) {
	t.Parallel()
	const beat = 20 * time.Millisecond
	f := newEventsFix(t, dockertest.FakeConfig{}, beat, 0)
	id, oldSecret := mintToken(t, f.authFixture, "admin", nil)
	onOld := openTokenStream(t, f, oldSecret)
	onOld.awaitHeartbeats(t, 1, "before the rotation")

	_, newSecret, err := f.access.RotateToken(context.Background(), tokenActor("admin"), "id-admin", id, access.RotateTokenInput{})
	if err != nil {
		t.Fatalf("rotate: %v", err)
	}
	onNew := openTokenStream(t, f, newSecret)
	onOld.awaitHeartbeats(t, 3, "during the overlap")
	onNew.awaitHeartbeats(t, 1, "of a stream opened with the new secret")

	// The overlap ends. The shared fake clock is read by the streams' goroutines, so the row ages
	// instead, as TestEventStreamEndsForAToken's expired case does: the old secret's overlap ended an
	// hour ago, as far as every read can tell.
	if _, err := f.st.Write.Exec(`UPDATE api_tokens SET prev_expires_at = prev_expires_at - ? WHERE id = ?`, int64(2*time.Hour), id); err != nil {
		t.Fatal(err)
	}
	rec := f.call(t, authReq{method: http.MethodGet, path: f.streamPath(), headers: map[string]string{"Authorization": "Bearer " + oldSecret}})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("the old secret after its overlap = %d %s, want 401", rec.Code, rec.Body)
	}
	onOld.endsWithinBeats(t, 1, "the old secret's overlap ended")
	onNew.awaitHeartbeats(t, 3, "after the overlap ended")

	if err := f.access.RevokeToken(context.Background(), tokenActor("admin"), "id-admin", id); err != nil {
		t.Fatal(err)
	}
	onNew.endsWithinBeats(t, 1, "the rotated token was revoked")
}

// "Stop the old secret now" ends a stream opened with the old secret at its next recheck, not only the
// next request (WR-01, D-11): a leaked secret does not keep a stream alive. The new secret's stream runs on.
func TestEventStreamEndsWhenTheOldSecretIsStopped(t *testing.T) {
	t.Parallel()
	const beat = 20 * time.Millisecond
	f := newEventsFix(t, dockertest.FakeConfig{}, beat, 0)
	id, oldSecret := mintToken(t, f.authFixture, "admin", nil)
	onOld := openTokenStream(t, f, oldSecret)
	onOld.awaitHeartbeats(t, 1, "before the rotation")

	_, newSecret, err := f.access.RotateToken(context.Background(), tokenActor("admin"), "id-admin", id, access.RotateTokenInput{StopPrevious: true})
	if err != nil {
		t.Fatalf("rotate: %v", err)
	}
	onNew := openTokenStream(t, f, newSecret)
	onOld.endsWithinBeats(t, 1, "the old secret was stopped")
	onNew.awaitHeartbeats(t, 3, "after the old secret was stopped")
}
