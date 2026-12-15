// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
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
}
