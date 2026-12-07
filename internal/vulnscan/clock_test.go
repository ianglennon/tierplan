// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// testClock is the clock every vulnscan test moves by hand (docs/testing.md, "Waiting in
// tests"). It is a stackops.Clock. After arms a timer and announces it, so a test that
// moves the clock waits for the code under test to be waiting (Tick) and never sleeps to
// find out. Advance fires every timer that has come due, in the order they fall due.
type testClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []clockTimer
	armed  chan struct{}
}

type clockTimer struct {
	at time.Time
	ch chan time.Time
}

var _ stackops.Clock = (*testClock)(nil)

func newTestClock(now time.Time) *testClock {
	return &testClock{now: now, armed: make(chan struct{}, 4096)}
}

// Now is the clock's time.
func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// After arms a timer that fires when the clock has moved on by d, and announces it.
func (c *testClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	c.timers = append(c.timers, clockTimer{at: c.now.Add(d), ch: ch})
	c.armed <- struct{}{}
	return ch
}

// Advance moves the clock on by d and fires every timer that is due, earliest first.
func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	var kept []clockTimer
	var due []clockTimer
	for _, t := range c.timers {
		if t.at.After(c.now) {
			kept = append(kept, t)
			continue
		}
		due = append(due, t)
	}
	slices.SortStableFunc(due, func(a, b clockTimer) int { return a.at.Compare(b.at) })
	for _, t := range due {
		t.ch <- c.now
	}
	c.timers = kept
}

// Tick waits for the code under test to arm its next timer, then moves the clock on by d.
func (c *testClock) Tick(t *testing.T, d time.Duration) {
	t.Helper()
	testsupport.Await(t, "the code under test to arm its next timer", c.armed)
	c.Advance(d)
}

// TestTestClock pins the clock's own behaviour, so a later plan's scheduler test fails for
// its own reason and not because the fake drifted.
func TestTestClock(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 7, 3, 30, 0, 0, time.UTC)
	c := newTestClock(start)
	if !c.Now().Equal(start) {
		t.Fatalf("Now = %v, want %v", c.Now(), start)
	}
	long := c.After(2 * time.Hour)
	short := c.After(time.Minute)
	for i := 0; i < 2; i++ {
		testsupport.Await(t, "an armed timer", c.armed)
	}

	c.Advance(30 * time.Second)
	select {
	case <-short:
		t.Fatal("a timer fired before it was due")
	default:
	}

	c.Advance(30 * time.Second)
	if got := testsupport.Await(t, "the short timer", short); !got.Equal(start.Add(time.Minute)) {
		t.Errorf("the short timer fired with %v, want %v", got, start.Add(time.Minute))
	}
	select {
	case <-long:
		t.Fatal("the long timer fired early")
	default:
	}

	c.Advance(2 * time.Hour)
	testsupport.Await(t, "the long timer", long)
	if want := start.Add(2*time.Hour + time.Minute); !c.Now().Equal(want) {
		t.Errorf("Now = %v, want %v", c.Now(), want)
	}
}

func TestTestClockTick(t *testing.T) {
	t.Parallel()
	c := newTestClock(time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC))
	done := make(chan time.Time, 1)
	go func() { done <- <-c.After(time.Minute) }()
	c.Tick(t, time.Minute)
	testsupport.Await(t, "the timer armed by the goroutine", done)
}
