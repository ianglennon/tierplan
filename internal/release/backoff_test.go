// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"
)

// testClock is a clock that moves when the test moves it. Nothing waits on it.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock() *testClock {
	return &testClock{now: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) After(time.Duration) <-chan time.Time { return nil }

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// TestBackoff is how long a host is left alone for what its answer says (D-08).
func TestBackoff(t *testing.T) {
	start := newTestClock().Now()
	date := func(d time.Duration) string { return start.Add(d).Format(http.TimeFormat) }
	unix := func(d time.Duration) string { return strconv.FormatInt(start.Add(d).Unix(), 10) }
	retry := func(value string) http.Header { return http.Header{"Retry-After": {value}} }
	reset := func(remaining, at string) http.Header {
		return http.Header{"X-Ratelimit-Remaining": {remaining}, "X-Ratelimit-Reset": {at}}
	}
	both := func(retryAfter, at string) http.Header {
		h := reset("0", at)
		h.Set("Retry-After", retryAfter)
		return h
	}
	for _, tc := range []struct {
		name   string
		status int
		header http.Header
		// want is how long the host is blocked; 0 is not at all.
		want time.Duration
	}{
		{"seconds", 429, retry("120"), 2 * time.Minute},
		{"a date", 429, retry(date(30 * time.Minute)), 30 * time.Minute},
		{"a refusal with seconds", 403, retry("60"), time.Minute},
		{"the reset of a used up limit", 403, reset("0", unix(20*time.Minute)), 20 * time.Minute},
		{"the reset of a limit with requests left", 403, reset("5", unix(20*time.Minute)), time.Hour},
		{"both, the reset later", 429, both("60", unix(10*time.Minute)), 10 * time.Minute},
		{"both, the seconds later", 429, both("900", unix(10*time.Minute)), 15 * time.Minute},
		{"a date in the past beside a reset", 429, both(date(-time.Hour), unix(5*time.Minute)), 5 * time.Minute},
		{"nothing named", 429, nil, time.Hour},
		{"nothing named, a refusal", 403, nil, time.Hour},
		{"negative seconds", 429, retry("-5"), time.Hour},
		{"no seconds", 429, retry("0"), time.Hour},
		{"a date in the past", 429, retry(date(-time.Minute)), time.Hour},
		{"a reset in the past", 403, reset("0", unix(-time.Minute)), time.Hour},
		{"seconds that do not parse", 429, retry("soon"), time.Hour},
		{"a reset that does not parse", 403, reset("0", "later"), time.Hour},
		{"more than 24 hours of seconds", 429, retry("172800"), 24 * time.Hour},
		{"more than 24 hours ahead", 429, retry(date(48 * time.Hour)), 24 * time.Hour},
		{"a reset more than 24 hours ahead", 403, reset("0", unix(100*time.Hour)), 24 * time.Hour},
		{"the largest seconds", 429, retry("9223372036854775807"), 24 * time.Hour},
		{"the largest reset", 403, reset("0", "9223372036854775807"), 24 * time.Hour},
		{"an answer", 200, retry("60"), 0},
		{"not found", 404, retry("60"), 0},
		{"a failure of the server", 503, retry("60"), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := newTestClock()
			b := newBackoff(clock)
			b.Note(registryHost, &http.Response{StatusCode: tc.status, Header: tc.header.Clone()})
			if tc.want == 0 {
				if b.Blocked(registryHost) || !b.Until(registryHost).IsZero() {
					t.Errorf("blocked until %v, want not at all", b.Until(registryHost))
				}
				return
			}
			end := start.Add(tc.want)
			if got := b.Until(registryHost); !got.Equal(end) {
				t.Errorf("blocked until %v, want %v", got, end)
			}
			clock.advance(tc.want - time.Nanosecond)
			if !b.Blocked(registryHost) {
				t.Error("not blocked just before the end")
			}
			clock.advance(time.Nanosecond)
			if b.Blocked(registryHost) || !b.Until(registryHost).IsZero() {
				t.Error("still blocked at the end")
			}
		})
	}

	t.Run("per host", func(t *testing.T) {
		for blocked, free := range map[string]string{notesHost: registryHost, registryHost: notesHost} {
			b := newBackoff(newTestClock())
			b.Note(blocked, &http.Response{StatusCode: 403})
			if !b.Blocked(blocked) || b.Blocked(free) {
				t.Errorf("after a 403 from %s: blocked %v, %s blocked %v", blocked, b.Blocked(blocked), free, b.Blocked(free))
			}
		}
	})

	t.Run("a later answer does not shorten a block", func(t *testing.T) {
		b := newBackoff(newTestClock())
		b.Note(registryHost, &http.Response{StatusCode: 429, Header: retry("3600")})
		b.Note(registryHost, &http.Response{StatusCode: 429, Header: retry("60")})
		if got, want := b.Until(registryHost), start.Add(time.Hour); !got.Equal(want) {
			t.Errorf("blocked until %v, want %v", got, want)
		}
	})
}
