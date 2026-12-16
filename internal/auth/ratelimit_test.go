// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package auth_test

import (
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/auth"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newClock() *clock { return &clock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)} }

func TestIPLimiterBurstThenDeny(t *testing.T) {
	c := newClock()
	l := auth.NewIPLimiter(12*time.Second, 5, 10*time.Minute, c.now)
	for i := 1; i <= 5; i++ {
		if !l.Allow("203.0.113.9") {
			t.Fatalf("call %d denied, want allowed within the burst", i)
		}
	}
	if l.Allow("203.0.113.9") {
		t.Fatal("6th call allowed, want denied")
	}
	if !l.Allow("198.51.100.1") {
		t.Fatal("a different IP must have its own budget")
	}
}

func TestIPLimiterRefills(t *testing.T) {
	c := newClock()
	l := auth.NewIPLimiter(12*time.Second, 5, 10*time.Minute, c.now)
	for range 5 {
		l.Allow("203.0.113.9")
	}
	if l.Allow("203.0.113.9") {
		t.Fatal("exhausted budget still allowed")
	}
	c.advance(11 * time.Second)
	if l.Allow("203.0.113.9") {
		t.Fatal("allowed before one interval has passed")
	}
	c.advance(2 * time.Second)
	if !l.Allow("203.0.113.9") {
		t.Fatal("denied after one interval has passed")
	}
}

func TestIPLimiterEvictsIdleEntries(t *testing.T) {
	c := newClock()
	l := auth.NewIPLimiter(12*time.Second, 5, 10*time.Minute, c.now)
	l.Allow("203.0.113.1")
	l.Allow("203.0.113.2")
	if got := l.Len(); got != 2 {
		t.Fatalf("Len = %d, want 2", got)
	}
	c.advance(11 * time.Minute)
	l.Allow("203.0.113.3")
	if got := l.Len(); got != 1 {
		t.Fatalf("Len after the TTL = %d, want 1 (only the fresh entry)", got)
	}
}

func TestIPLimiterActiveEntryIsNotEvicted(t *testing.T) {
	c := newClock()
	l := auth.NewIPLimiter(12*time.Second, 5, 10*time.Minute, c.now)
	for range 5 {
		l.Allow("203.0.113.1")
	}
	// Keep hammering across several TTLs: an attacker must not get a fresh
	// budget by being evicted while still active.
	for range 30 {
		c.advance(time.Minute)
		l.Allow("203.0.113.1")
	}
	if l.Len() != 1 {
		t.Fatalf("Len = %d, want 1", l.Len())
	}
}

func TestIPLimiterSharesOneBudgetPerIPv6Slash64(t *testing.T) {
	c := newClock()
	l := auth.NewIPLimiter(time.Hour, 1, 10*time.Minute, c.now)
	if !l.Allow("2001:db8:1:2::a") {
		t.Fatal("first address in the /64 denied")
	}
	if l.Allow("2001:db8:1:2::b") {
		t.Fatal("second address in the same /64 allowed, want the shared budget spent")
	}
	if !l.Allow("2001:db8:1:3::a") {
		t.Fatal("an address in another /64 must have its own budget")
	}
}

func TestIPLimiterIPv4MappedSharesTheIPv4Budget(t *testing.T) {
	c := newClock()
	l := auth.NewIPLimiter(time.Hour, 1, 10*time.Minute, c.now)
	if !l.Allow("::ffff:192.0.2.1") {
		t.Fatal("mapped address denied")
	}
	if l.Allow("192.0.2.1") {
		t.Fatal("the plain IPv4 form allowed, want the mapped form's budget shared")
	}
	if !l.Allow("192.0.2.2") {
		t.Fatal("a different IPv4 address must have its own budget")
	}
}

func TestIPLimiterNonAddressKeysAreUnchanged(t *testing.T) {
	c := newClock()
	l := auth.NewIPLimiter(time.Hour, 1, 10*time.Minute, c.now)
	if !l.Allow("id-admin") || !l.Allow("id-other") {
		t.Fatal("user IDs must have separate budgets")
	}
	if l.Allow("id-admin") {
		t.Fatal("a user ID's own budget must still run out")
	}
}

func TestIPLimiterCapRefusesNewKeysWhenFullAndSweepsIdleOnes(t *testing.T) {
	c := newClock()
	l := auth.NewIPLimiter(time.Hour, 1, 10*time.Minute, c.now)
	if got := l.MaxEntries(); got != 65536 {
		t.Fatalf("default cap = %d, want 65536", got)
	}
	l.SetMaxEntries(3)
	for _, k := range []string{"203.0.113.1", "203.0.113.2", "203.0.113.3"} {
		if !l.Allow(k) {
			t.Fatalf("%s denied while the table had room", k)
		}
	}
	if l.Allow("203.0.113.4") {
		t.Fatal("a new key was accepted into a full table")
	}
	if got := l.Len(); got != 3 {
		t.Fatalf("Len = %d, want 3 (the table must not grow)", got)
	}
	if l.Allow("203.0.113.1") {
		t.Fatal("an existing key must keep its own (spent) budget")
	}
	c.advance(11 * time.Minute)
	if !l.Allow("203.0.113.4") {
		t.Fatal("a new key refused although the idle entries could be swept")
	}
	if got := l.Len(); got != 1 {
		t.Fatalf("Len after the sweep = %d, want 1", got)
	}
}

// TestIPLimiterExhaustedFailsClosedWhenFull: an address the full table cannot hold is reported
// exhausted, not free, and a swept table lets it through again (IN-02).
func TestIPLimiterExhaustedFailsClosedWhenFull(t *testing.T) {
	c := newClock()
	l := auth.NewIPLimiter(6*time.Second, 10, 10*time.Minute, c.now)
	l.SetMaxEntries(2)
	l.Allow("203.0.113.1")
	l.Allow("203.0.113.2")

	if ex, wait := l.Exhausted("203.0.113.3"); !ex || wait != 6*time.Second {
		t.Fatalf("new address, full table: exhausted %v wait %v, want true 6s", ex, wait)
	}
	if ex, _ := l.Exhausted("203.0.113.1"); ex {
		t.Fatal("an address the table holds, with budget left, is exhausted")
	}
	if got := l.Len(); got != 2 {
		t.Fatalf("a peek changed the table to %d entries, want 2", got)
	}
	c.advance(11 * time.Minute)
	if ex, wait := l.Exhausted("203.0.113.3"); ex || wait != 0 {
		t.Fatalf("after the idle entries aged out: exhausted %v wait %v, want false 0", ex, wait)
	}
}

func TestAddrKeyNormalisesLikeTheLimiter(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"an IPv6 address becomes its /64 prefix", "2001:db8:1:2::ffff", "2001:db8:1:2::/64"},
		{"another address of the same /64 gives the same key", "2001:db8:1:2:a:b:c:d", "2001:db8:1:2::/64"},
		{"an IPv4-mapped address becomes its IPv4 text", "::ffff:198.51.100.9", "198.51.100.9"},
		{"an IPv4 address is unchanged", "198.51.100.9", "198.51.100.9"},
		{"a zone is dropped", "fe80::1%eth0", "fe80::/64"},
		{"a text that is not an address is unchanged", "id-admin", "id-admin"},
		{"an empty text is unchanged", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := auth.AddrKey(tc.in); got != tc.want {
				t.Errorf("AddrKey(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestIPLimiterExhausted: the peek tells when an address has no attempt left and
// for how long, and never spends an attempt or adds an entry (D-12).
func TestIPLimiterExhausted(t *testing.T) {
	c := newClock()
	l := auth.NewIPLimiter(6*time.Second, 10, 10*time.Minute, c.now)

	if ex, wait := l.Exhausted("203.0.113.9"); ex || wait != 0 {
		t.Fatalf("an unseen address: exhausted %v wait %v, want false 0", ex, wait)
	}
	if got := l.Len(); got != 0 {
		t.Fatalf("a peek added %d entries, want none", got)
	}

	for i := 1; i <= 9; i++ {
		l.Allow("203.0.113.9")
	}
	if ex, _ := l.Exhausted("203.0.113.9"); ex {
		t.Fatal("exhausted with one attempt left")
	}
	// A peek never spends: the tenth call is still allowed, however often we looked.
	for range 20 {
		l.Exhausted("203.0.113.9")
	}
	if !l.Allow("203.0.113.9") {
		t.Fatal("the tenth call was refused after peeks")
	}
	ex, wait := l.Exhausted("203.0.113.9")
	if !ex || wait != 6*time.Second {
		t.Fatalf("after the burst: exhausted %v wait %v, want true 6s", ex, wait)
	}
	if l.Allow("203.0.113.9") {
		t.Fatal("an eleventh call was allowed")
	}

	c.advance(2500 * time.Millisecond)
	ex, wait = l.Exhausted("203.0.113.9")
	if !ex || wait != 3500*time.Millisecond {
		t.Fatalf("after 2.5 s: exhausted %v wait %v, want true 3.5s", ex, wait)
	}
	c.advance(3500 * time.Millisecond)
	if ex, wait := l.Exhausted("203.0.113.9"); ex || wait != 0 {
		t.Fatalf("after one interval: exhausted %v wait %v, want false 0", ex, wait)
	}
	if !l.Allow("203.0.113.9") {
		t.Fatal("not allowed after one interval")
	}
	if l.Allow("203.0.113.9") {
		t.Fatal("allowed twice after one interval")
	}

	// Two addresses of one IPv6 /64 are one key.
	for range 10 {
		l.Allow("2001:db8:1:2::1")
	}
	if ex, _ := l.Exhausted("2001:db8:1:2::ffff"); !ex {
		t.Fatal("a second address of the same /64 is not exhausted")
	}
	if ex, _ := l.Exhausted("2001:db8:1:3::1"); ex {
		t.Fatal("an address of another /64 is exhausted")
	}
	if got := l.Len(); got != 2 {
		t.Fatalf("Len = %d, want 2 (one IPv4, one /64)", got)
	}
}
