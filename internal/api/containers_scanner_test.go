// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/scanwire"
)

// The scanner container TierPlan's agent runs on a host (plan 30-20, D-20). It is marked as TierPlan's own in the
// list, and the action, network and shell paths give it the own-container care from a fresh inspect. Docker is a
// fake daemon behind the real monitor, snapshot cache and aggregator; the router, policy, CSRF guard and audit
// writer are the real ones.

const (
	scannerID   = "scanner-1"
	scannerName = "tierplan-scanner"
)

// scannerLabels are the labels the agent puts on the scanner container: the role and the keep label.
func scannerLabels() map[string]string {
	return map[string]string{scanwire.RoleLabel: scanwire.RoleScanner, scanwire.KeepLabel: "true"}
}

func scannerEngine() dockertest.FakeConfig {
	return dockertest.FakeConfig{
		Hostname: "node-1", Version: "29.1.0",
		Containers: []dockertest.FakeContainer{
			{ID: scannerID, Names: []string{"/" + scannerName}, Image: "tierplan-scanner:edge", State: "running", Status: "Up 1 hour", Labels: scannerLabels()},
			// The keep label alone is not the scanner: anyone can set it.
			{ID: "kept-1", Names: []string{"/kept"}, State: "running", Status: "Up 1 hour", Labels: map[string]string{scanwire.KeepLabel: "true"}},
			{ID: "plain-1", Names: []string{"/plain"}, State: "running", Status: "Up 1 hour"},
		},
	}
}

func TestContainerListMarksTheScanner(t *testing.T) {
	t.Parallel()
	f, e := dashEnv(t, scannerEngine())

	want := map[string]string{scannerName: "scanner", "kept": "", "plain": ""}
	kinds := map[string]string{}
	for _, it := range listContainersFor(t, f, e, "").Items {
		kinds[it.Name] = it.SelfKind
	}
	for name, kind := range want {
		got, listed := kinds[name]
		if !listed {
			t.Errorf("list: %s is missing from %v", name, kinds)
			continue
		}
		if got != kind {
			t.Errorf("list: selfKind of %s = %q, want %q", name, got, kind)
		}
	}
}
