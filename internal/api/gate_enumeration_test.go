// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"testing"

	"github.com/ianglennon/tierplan/internal/stackops/stackopstest"
)

// Phase 35, D-22: which paths reach the scan-before-switch gate and which are exempt, and why.

// A swarm stack deploy that changes an image asks the gate the fixture was built with, through StacksDeps.Scan and ops().
func TestGateEnumerationWiring(t *testing.T) {
	t.Parallel()
	gate := stackopstest.NewFakeScanGate()
	f, e := stackEnvTuned(t, func(f *envFix) { f.scanGate = gate })
	admin := f.caller(t, e, "envadmin-1", "admin")
	operator := f.caller(t, e, "operator-1", "operator")
	st := newStack(t, admin, "wired")

	f.deployGood(t, operator, st.ID, composeWeb127)

	if n := gate.Judged(); n != 1 {
		t.Fatalf("Judge was called %d times for one swarm deploy, want 1", n)
	}
}
