// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package access

import (
	"testing"
	"time"
)

// The pure rule behind the token expiry warnings (plan 44-07, D-14 to D-16, AM-04, AM-05). It lives in the
// package itself because the rule is not exported; the same boundaries run through the service in
// token_warnings_test.go, so the query's bounds are proven to be no tighter than the rule.

const stageDay = 24 * time.Hour

var stageCreated = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// stageWant is -1 for no item, otherwise the threshold in days.
func checkStage(t *testing.T, life, remaining time.Duration, want int) {
	t.Helper()
	expires := stageCreated.Add(life)
	now := expires.Add(-remaining)
	days, ok := tokenWarningStage(stageCreated, expires, now)
	if want < 0 {
		if ok {
			t.Errorf("life %v, %v left: threshold %d, want no item", life, remaining, days)
		}
		return
	}
	if !ok || days != want {
		t.Errorf("life %v, %v left: threshold %d ok=%v, want %d", life, remaining, days, ok, want)
	}
}

func TestTokenWarningsStages(t *testing.T) {
	const life = 90 * stageDay
	for _, c := range []struct {
		name      string
		remaining time.Duration
		want      int
	}{
		{"14 days plus 1 ns", 14*stageDay + 1, -1},
		{"exactly 14 days", 14 * stageDay, 14},
		{"7 days plus 1 ns", 7*stageDay + 1, 14},
		{"exactly 7 days", 7 * stageDay, 7},
		{"1 day plus 1 ns", stageDay + 1, 7},
		{"exactly 1 day", stageDay, 1},
		{"1 ns", 1, 1},
		{"the expiry instant", 0, 0},
		{"7 days minus 1 ns after it", -(7*stageDay - 1), 0},
		{"exactly 7 days after it", -7 * stageDay, -1},
		{"8 days after it", -8 * stageDay, -1},
	} {
		t.Run(c.name, func(t *testing.T) { checkStage(t, life, c.remaining, c.want) })
	}
}

func TestTokenWarningsLife(t *testing.T) {
	// D-15: a threshold applies only to a token whose life is longer than it.
	checkStage(t, 14*stageDay, 14*stageDay, -1) // a life of exactly 14 days never gives 14 ...
	checkStage(t, 14*stageDay, 7*stageDay, 7)   // ... and gives 7 at 7 days
	checkStage(t, 14*stageDay+1, 14*stageDay, 14)
	checkStage(t, 10*stageDay, 9*stageDay, -1) // a 10-day life with 9 days left gives none
	checkStage(t, 3*stageDay, 2*stageDay, -1)  // a 3-day life gives none until 1 day is left
	checkStage(t, 3*stageDay, 7*stageDay, -1)
	checkStage(t, 3*stageDay, stageDay, 1)
	// AM-05: an expired item only for a life longer than 1 day.
	checkStage(t, stageDay, stageDay, -1) // a life of exactly 1 day gives none before ...
	checkStage(t, stageDay, 1, -1)
	checkStage(t, stageDay, 0, -1) // ... or after its expiry
	checkStage(t, stageDay, -stageDay, -1)
	checkStage(t, stageDay+1, stageDay, 1) // 1 day plus 1 ns gives 1 and then 0
	checkStage(t, stageDay+1, 0, 0)
	checkStage(t, time.Hour, 0, -1)
}
