// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"net/http"
	"strconv"
	"sync"
	"time"
)

const (
	// blockUnnamed is how long a host is left alone when its answer names no time to wait for.
	blockUnnamed = time.Hour
	// blockMax is the longest a host is left alone, whatever its answer names.
	blockMax = 24 * time.Hour
)

// backoff keeps, per host, until when the check leaves that host alone after a 403 or a 429 (D-08).
// It lives as long as the service does, so a later round still knows of a block. It is held in
// memory only: after a restart the stored time of the last check keeps the next round away (D-02).
type backoff struct {
	clock Clock
	mu    sync.Mutex
	until map[string]time.Time
}

func newBackoff(clock Clock) *backoff {
	return &backoff{clock: clock, until: map[string]time.Time{}}
}

// Note takes down what host's answer asks. An answer that is neither a 403 nor a 429 asks nothing.
func (b *backoff) Note(host string, res *http.Response) {
	if res.StatusCode != http.StatusForbidden && res.StatusCode != http.StatusTooManyRequests {
		return
	}
	now := b.clock.Now()
	until := named(res.Header, now)
	if until.IsZero() {
		until = now.Add(blockUnnamed)
	}
	if latest := now.Add(blockMax); until.After(latest) {
		until = latest
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if until.After(b.until[host]) {
		b.until[host] = until
	}
}

// Until is when host's block ends, and zero when it has none. At that time it has none.
func (b *backoff) Until(host string) time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	until, blocked := b.until[host]
	if !blocked || !b.clock.Now().Before(until) {
		return time.Time{}
	}
	return until
}

// Blocked says whether a request to host is to be held back now.
func (b *backoff) Blocked(host string) bool { return !b.Until(host).IsZero() }

// named is the time after now that an answer with h names: by Retry-After, in seconds or as a date,
// or by GitHub's x-ratelimit-reset once no request is left, and the later of the two when it names
// both. It is zero when h names none: a value that is in the past or does not parse is none.
func named(h http.Header, now time.Time) time.Time {
	var at time.Time
	later := func(t time.Time) {
		if t.After(now) && t.After(at) {
			at = t
		}
	}
	// One past the longest block, so that neither sum below can overflow.
	const beyond = blockMax + time.Second
	if value := h.Get("Retry-After"); value != "" {
		if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
			if seconds > 0 {
				later(now.Add(time.Duration(min(seconds, int64(beyond/time.Second))) * time.Second))
			}
		} else if date, err := http.ParseTime(value); err == nil {
			later(date)
		}
	}
	if h.Get("X-Ratelimit-Remaining") == "0" {
		if reset, err := strconv.ParseInt(h.Get("X-Ratelimit-Reset"), 10, 64); err == nil {
			later(time.Unix(min(reset, now.Add(beyond).Unix()), 0).UTC())
		}
	}
	return at
}
