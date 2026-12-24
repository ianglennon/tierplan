// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/release"
	"github.com/ianglennon/tierplan/internal/server"
	"github.com/ianglennon/tierplan/internal/server/servertest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// tickClock is a clock the test moves. After arms a timer and announces how long it is for, so that
// a test knows the server is waiting and never sleeps to find out.
type tickClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []tickTimer
	armed  chan time.Duration
}

type tickTimer struct {
	at time.Time
	ch chan time.Time
}

func newTickClock() *tickClock {
	return &tickClock{now: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC), armed: make(chan time.Duration, 4096)}
}

func (c *tickClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *tickClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	if d <= 0 {
		ch <- c.now
	} else {
		c.timers = append(c.timers, tickTimer{at: c.now.Add(d), ch: ch})
	}
	c.armed <- d
	return ch
}

func (c *tickClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	kept := c.timers[:0]
	for _, t := range c.timers {
		if !t.at.After(c.now) {
			t.ch <- c.now
			continue
		}
		kept = append(kept, t)
	}
	c.timers = kept
}

// waits reads the waits that are armed until one of them fits.
func (c *tickClock) waits(t *testing.T, what string, fits func(time.Duration) bool) {
	t.Helper()
	for !fits(testsupport.Await(t, what, c.armed)) {
		continue
	}
}

// TestReleaseScheduleOnServer: a release build checks by itself, soon after its start and 6 hours
// later, and a switch turned off during a check leaves nothing more to be sent (REL-01, REL-02;
// D-02, D-20).
func TestReleaseScheduleOnServer(t *testing.T) {
	clock := newTickClock()
	r := newScheduledReleaseRig(t, "v0.3.0", func(o *server.ReleaseCheckOptions) { o.Clock = clock })
	sent := func() int { return len(r.registry.Requests()) }
	ended := func() release.Outcome {
		t.Helper()
		return testsupport.Await(t, "the release check to end", r.rounds)
	}
	// The limit of a round is 2 minutes, and no wait of the schedule below is.
	soon := func(d time.Duration) bool { return d > 0 && d <= 10*time.Minute && d != 2*time.Minute }
	later := func(d time.Duration) bool { return d >= 6*time.Hour && d <= 6*time.Hour+10*time.Minute }

	clock.waits(t, "the first round to be scheduled", soon)
	if n := sent(); n != 0 {
		t.Fatalf("%d requests before the first round was due", n)
	}
	clock.advance(10 * time.Minute)
	if out := ended(); out.Err != nil || out.Offer != "v0.4.0" {
		t.Fatalf("the first round: %+v", out)
	}
	first := sent()

	clock.waits(t, "the second round to be scheduled", later)
	if n := sent(); n != first {
		t.Fatalf("%d requests before the second round was due", n-first)
	}
	clock.advance(6*time.Hour + 10*time.Minute)
	if out := ended(); out.Err != nil || out.Offer != "v0.4.0" {
		t.Fatalf("the second round: %+v", out)
	}

	// The third is held at its first request, and the switch goes off. Nothing releases it: the
	// request ends because the round does.
	arrived, release := r.registry.Hold(0)
	defer release()
	clock.waits(t, "the third round to be scheduled", later)
	clock.advance(6*time.Hour + 10*time.Minute)
	testsupport.Await(t, "the held request", arrived)
	held := sent()
	r.turn(t, false)
	if out := ended(); !out.Cancelled || out.Code != "" {
		t.Fatalf("the round that was turned off: %+v", out)
	}
	clock.advance(24 * time.Hour)
	clock.waits(t, "the scheduler to look again", func(d time.Duration) bool { return d == time.Minute })
	if n := sent(); n != held || len(r.rounds) != 0 {
		t.Fatalf("%d requests and %d rounds after the check was turned off", n-held, len(r.rounds))
	}

	// On again: a check starts, and the answer already says so. It is held, and the server stops.
	arrived, release = r.registry.Hold(0)
	defer release()
	if s := r.turn(t, true); !s.Checking {
		t.Fatalf("the answer to turning it on: %+v, want checking", s)
	}
	testsupport.Await(t, "the held request", arrived)
	r.Restart("")
	if out := ended(); !out.Cancelled {
		t.Fatalf("the round that the stop ended: %+v", out)
	}
}

// TestReleasePagesStartNoCheck: opening TierPlan, signing in and loading a page start no check
// (D-02).
func TestReleasePagesStartNoCheck(t *testing.T) {
	r := newReleaseRig(t, "v0.3.0")
	for range 20 {
		if s := r.state(t); s.Checking || s.LastCheckAt != "" {
			t.Fatalf("state: %+v, want no check", s)
		}
		for _, path := range []string{"/api/warnings", "/api/version"} {
			if code, body := r.Do(http.MethodGet, path, nil); code != http.StatusOK {
				t.Fatalf("GET %s: %d %s", path, code, body)
			}
		}
	}
	if n := len(r.registry.Requests()); n != 0 {
		t.Fatalf("%d requests were made by reading pages", n)
	}
	// Rounds are made one after another, so one that a page had asked for would have run first.
	r.check(t)
	if n := r.roundsSent(); n != 1 || len(r.rounds) != 0 {
		t.Fatalf("%d rounds reached the registry, want the one asked for", n)
	}
}

// newScheduledReleaseRig is newReleaseRig with the scheduler running.
func newScheduledReleaseRig(t *testing.T, version string, seams ...func(*server.ReleaseCheckOptions)) *releaseRig {
	t.Helper()
	return startReleaseRig(t, servertest.Options{Host: "127.0.0.1", Version: version, ReleaseSchedule: true}, seams...)
}
