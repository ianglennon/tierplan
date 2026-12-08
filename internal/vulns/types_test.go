// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulns

import (
	"testing"
	"time"
)

func TestDefaultThresholds(t *testing.T) {
	d := DefaultThresholds()
	if d.NotifyMin != 70 || d.BlockMin != 90 {
		t.Fatalf("got %+v", d)
	}
	if !ValidThreshold(d.NotifyMin) || !ValidThreshold(d.BlockMin) {
		t.Fatal("defaults must be valid")
	}
}

func TestValidThreshold(t *testing.T) {
	for v, want := range map[int]bool{0: false, 101: false, 1: true, 100: true, -5: false, 70: true} {
		if got := ValidThreshold(v); got != want {
			t.Errorf("ValidThreshold(%d) = %v, want %v", v, got, want)
		}
	}
}

func TestIgnoreActive(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	if !(Ignore{}).Active(now) || !(Ignore{}).Active(now.AddDate(100, 0, 0)) {
		t.Fatal("a zero ExpiresAt is active at any time")
	}
	i := Ignore{ExpiresAt: now}
	if !i.Active(now.Add(-time.Nanosecond)) {
		t.Fatal("active one nanosecond before expiry")
	}
	if i.Active(now) {
		t.Fatal("not active at ExpiresAt exactly")
	}
	if i.Active(now.Add(time.Second)) {
		t.Fatal("not active after expiry")
	}
}

func TestIgnoreScope(t *testing.T) {
	if got := (Ignore{}).Scope(); got != ScopeAll {
		t.Errorf("got %q", got)
	}
	if got := (Ignore{EnvID: "env-1"}).Scope(); got != ScopeEnvironment {
		t.Errorf("got %q", got)
	}
}

func TestValidCategory(t *testing.T) {
	for c, want := range map[string]bool{"not_affected": true, "accepted_risk": true, "mitigated": true, "": false, "fixed": false} {
		if got := ValidCategory(c); got != want {
			t.Errorf("ValidCategory(%q) = %v, want %v", c, got, want)
		}
	}
}
