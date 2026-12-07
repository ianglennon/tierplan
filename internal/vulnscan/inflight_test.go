// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import "testing"

func TestInFlightSet(t *testing.T) {
	t.Parallel()
	f := NewInFlight()
	if f.Exporting("env-a", "node-1", "img") {
		t.Fatal("an empty set reports an export")
	}

	f.Add("env-a", "node-1", "img")
	f.Add("env-a", "node-1", "img")
	f.Remove("env-a", "node-1", "img")
	if !f.Exporting("env-a", "node-1", "img") {
		t.Error("two Adds and one Remove still leave the image exporting")
	}
	if f.Exporting("env-a", "node-2", "img") || f.Exporting("env-b", "node-1", "img") || f.Exporting("env-a", "node-1", "other") {
		t.Error("another node, environment or image reads as exporting")
	}
	f.Remove("env-a", "node-1", "img")
	if f.Exporting("env-a", "node-1", "img") {
		t.Error("the second Remove did not clear it")
	}

	// A Remove of what was never added changes nothing and cannot push the count below zero.
	f.Remove("env-a", "node-1", "img")
	f.Add("env-a", "node-1", "img")
	if !f.Exporting("env-a", "node-1", "img") {
		t.Error("an extra Remove made the next Add count for nothing")
	}

	var nilSet *InFlight
	if nilSet.Exporting("env-a", "node-1", "img") {
		t.Error("a nil set reports an export")
	}
}
