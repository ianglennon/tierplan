// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package auth

import "time"

// SetDummyVerify replaces the dummy hash check, so a test can count how many
// times a sign-in for an unknown or locked account pays for one (D-30).
func (l *Login) SetDummyVerify(f func(string)) { l.dummy = f }

// SetMaxEntries lowers the limiter's entry cap so a test can fill it.
func (l *IPLimiter) SetMaxEntries(n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.maxEntries = n
}

// MaxEntries reports the limiter's entry cap.
func (l *IPLimiter) MaxEntries() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.maxEntries
}

// SetMaxPending lowers how many distinct suppressed-refusal keys the throttle
// holds before it folds new ones into a per-action overflow summary.
func (t *AuditThrottle) SetMaxPending(n int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.maxPending = n
}

// Pending is how many keys currently hold suppressed refusals.
func (t *AuditThrottle) Pending() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.pending)
}

// Pending is how many tokens hold a use that no flush has written yet.
func (u *TokenUsage) Pending() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.pending)
}

// PendingAt is the instant of a token's pending use, and whether there is one.
func (u *TokenUsage) PendingAt(tokenID string) (time.Time, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	e, ok := u.pending[tokenID]
	return e.at, ok
}

// Windows is how many token and address windows are open.
func (u *TokenUsage) Windows() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.windows)
}

// Restore puts a use back as a failed flush does, so a test can order it against a
// newer Touch.
func (u *TokenUsage) Restore(tokenID, ip string, at time.Time) {
	u.restore(map[string]usageEntry{tokenID: {at: at, ip: ip}})
}

// MaxUsageKeys is the cap of the windows map.
const MaxUsageKeys = maxUsageKeys
