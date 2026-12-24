// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// A fleet run is not cut off by its own client, whose retry would be answered with what the cut run made of the
// environments (plan 49 review, WR-B1). It is cut off by the server stopping and by its own time limit, and what it did
// not get to is jobs_unavailable, never offline.

// heldResolver is the environment lookup of the run, which a test holds for one environment.
type heldResolver struct {
	httpx.EnvResolver
	hold atomic.Pointer[func(ctx context.Context, envID string) error]
}

func (h *heldResolver) Resolve(ctx context.Context, envID string) (httpx.Env, error) {
	if hold := h.hold.Load(); hold != nil {
		if err := (*hold)(ctx, envID); err != nil {
			return httpx.Env{}, err
		}
	}
	return h.EnvResolver.Resolve(ctx, envID)
}

// cutFleet is a keyed fleet of two environments where the lookup of the second is held, once the run has made the job of
// the first, until open is called or the run's context ends.
type cutFleet struct {
	*keyedFleet
	// first is closed once the job of the first environment is on record.
	first <-chan struct{}
	open  func()
}

// newCutFleet builds one. onFirst, when not nil, is called as the first job is recorded, and onHeld when the held lookup
// has seen that and before it waits; with onHeld returning true the lookup goes on at once.
func newCutFleet(t *testing.T, limit time.Duration, onFirst func(), onHeld func(*cutFleet) bool) *cutFleet {
	t.Helper()
	res := &heldResolver{}
	k := newKeyedFleet(t, func(f *envFix) {
		f.fleetRunTimeout = limit
		f.stackEnvs = func(next httpx.EnvResolver) httpx.EnvResolver { res.EnvResolver = next; return res }
	})
	first, openCh := make(chan struct{}), make(chan struct{})
	c := &cutFleet{keyedFleet: k, first: first, open: sync.OnceFunc(func() { close(openCh) })}
	t.Cleanup(c.open)
	recorded := sync.OnceFunc(func() {
		if onFirst != nil {
			onFirst()
		}
		close(first)
	})
	k.record.recorded = recorded
	test := testsupport.Context(t)
	hold := func(ctx context.Context, envID string) error {
		if envID != k.b {
			return nil
		}
		if limit == 0 {
			select {
			case <-first:
			case <-ctx.Done():
				return ctx.Err()
			case <-test.Done():
				return test.Err()
			}
		}
		if onHeld != nil && onHeld(c) {
			return nil
		}
		select {
		case <-openCh:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-test.Done():
			return test.Err()
		}
	}
	res.hold.Store(&hold)
	return c
}

// run is the answer to the run of the two workloads with an update on offer.
func (c *cutFleet) run(t *testing.T) (*httptest.ResponseRecorder, bulkAnswer) {
	t.Helper()
	from := c.session
	from.body = bulkBody(c.items()[:2]...)
	rec := c.f.call(t, keyed(from, "cut-run"))
	if rec.Code != http.StatusOK && rec.Code != http.StatusAccepted {
		t.Fatalf("run: %d %s", rec.Code, rec.Body)
	}
	return rec, decode[bulkAnswer](t, &envRec{rec.Code, rec.Body.Bytes(), ""})
}

// A client that leaves while the run is under way does not stop it: both environments are started, the answer under the key
// says so, and a repeat sent meanwhile waits and then reads the same.
func TestFleetRunOutlivesItsClient(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"gone", ""} {
		t.Run("key="+key, func(t *testing.T) {
			t.Parallel()
			ctx, leave := context.WithCancel(testsupport.Context(t))
			defer leave()
			c := newCutFleet(t, 0, leave, nil)
			from := c.session
			from.body = bulkBody(c.items()...)
			if key != "" {
				from = keyed(from, key)
			}
			gone := from
			gone.ctx = ctx
			answered := make(chan *httptest.ResponseRecorder, 1)
			go func() { answered <- c.f.do(t, c.f.h, gone) }()
			testsupport.Await(t, "the first job", c.first)

			again := make(chan *httptest.ResponseRecorder, 1)
			if key != "" {
				go func() { again <- c.f.do(t, c.f.h, from) }()
				waitHeld(t, c.f.envFix, 1)
			}
			c.open()
			rec := testsupport.Await(t, "the run whose client left", answered)
			if rec.Code != http.StatusAccepted {
				t.Fatalf("run: %d %s, want 202", rec.Code, rec.Body)
			}
			ans := decode[bulkAnswer](t, &envRec{rec.Code, rec.Body.Bytes(), ""})
			if len(ans.Jobs) != 2 || len(ans.Skipped) != 3 {
				t.Fatalf("run = %s, want two jobs and three workloads skipped", rec.Body)
			}
			if r := ans.reasons(); r["container/ghost-a"] != "not_selectable" || r["service/ghost-b"] != "not_selectable" {
				t.Errorf("skipped = %v, want both environments judged as they are", r)
			}
			if key == "" {
				return
			}
			jobA, jobB := ans.jobOf(t, c.a), ans.jobOf(t, c.b)
			assertFleetRunning(t, testsupport.Await(t, "the repeat that waited", again), ref(c.a, jobA), ref(c.b, jobB))
			c.ended(t, 0, jobA)
			c.ended(t, 1, jobB)
			replay := c.f.call(t, from)
			replayOfFleet(t, replay)
			if !sameJSON(t, rec.Body.Bytes(), replay.Body.Bytes()) {
				t.Errorf("the repeat = %s\nwant the first answer: %s", replay.Body, rec.Body)
			}
			if n := c.f.countRows(t, "jobs"); n != 2 {
				t.Errorf("%d jobs on record, want two", n)
			}
		})
	}
}

// assertNotReached requires that the second environment's workload reads jobs_unavailable and was not started.
func (c *cutFleet) assertNotReached(t *testing.T, rec *httptest.ResponseRecorder, ans bulkAnswer) {
	t.Helper()
	if got := ans.reasons()["service/web"]; got != "jobs_unavailable" {
		t.Errorf("the environment not reached reads %q, want jobs_unavailable: %s", got, rec.Body)
	}
	if slices.ContainsFunc(ans.Skipped, func(s bulkSkipped) bool { return s.Reason == "offline" }) {
		t.Errorf("an environment reads offline: %s", rec.Body)
	}
	for _, j := range ans.Jobs {
		if j.EnvID == c.b {
			t.Errorf("a job was started for the environment not reached: %s", rec.Body)
		}
	}
	if h, held := c.f.stackLocks.Held(c.b); held {
		t.Errorf("the lock of the environment not reached is held: %+v", h)
	}
}

// A server that stops ends the run at once: what it has started stands, and nothing more is started.
func TestFleetRunEndsWhenTheServerStops(t *testing.T) {
	t.Parallel()
	c := newCutFleet(t, 0, nil, func(c *cutFleet) bool {
		c.f.jobWaits.Stop()
		return false
	})
	rec, ans := c.run(t)
	c.assertNotReached(t, rec, ans)
	if len(ans.Jobs) != 1 || ans.jobOf(t, c.a) == "" {
		t.Errorf("run = %s, want the job that had started", rec.Body)
	}
}

// A token that is revoked while the run is under way starts nothing more: what had started stands, and the rest reads as
// what the caller may not do.
func TestFleetRunStopsWithItsCredential(t *testing.T) {
	t.Parallel()
	c := newCutFleet(t, 0, nil, func(c *cutFleet) bool {
		var id string
		if err := c.f.st.Read.QueryRowContext(context.Background(), "SELECT id FROM api_tokens").Scan(&id); err != nil {
			t.Errorf("read the token: %v", err)
		}
		if err := c.f.access.AdminRevokeToken(context.Background(), tokenActor("admin"), id); err != nil {
			t.Errorf("revoke the token: %v", err)
		}
		return true
	})
	c.session = c.token
	rec, ans := c.run(t)
	if len(ans.Jobs) != 1 || ans.jobOf(t, c.a) == "" {
		t.Errorf("run = %s, want only the job that had started", rec.Body)
	}
	if got := ans.reasons()["service/web"]; got != "no_permission" {
		t.Errorf("the environment after the revocation reads %q, want no_permission: %s", got, rec.Body)
	}
}

// A job hub that closed starts nothing, and what it refused does not read offline.
func TestFleetRunAfterTheHubClosed(t *testing.T) {
	t.Parallel()
	c := newCutFleet(t, 0, nil, func(c *cutFleet) bool {
		c.f.jobHub.Close()
		return true
	})
	rec, ans := c.run(t)
	c.assertNotReached(t, rec, ans)
}

// The run has a time limit of its own. An environment it does not get to within it is jobs_unavailable.
func TestFleetRunTimeLimit(t *testing.T) {
	t.Parallel()
	// Long enough that the first environment is normally reached; the test asserts nothing of it either way.
	c := newCutFleet(t, 500*time.Millisecond, nil, nil)
	rec, ans := c.run(t)
	c.assertNotReached(t, rec, ans)
}
