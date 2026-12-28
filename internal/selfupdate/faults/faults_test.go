// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

//go:build !selfupdatetest

package faults

import (
	"context"
	"testing"
	"testing/fstest"
)

// The build that is published has no fault, whatever its environment says.
func TestNoFaultWithoutTheTag(t *testing.T) {
	t.Setenv("TIERPLAN_SELFUPDATE_TEST_STOP", "stopped")
	if ExitsAfterMigration || DiesWhenReady || SlowMigration || NeverReady || Sick {
		t.Error("a build without the tag has a fault")
	}
	if HelperStop(t.TempDir()) != nil {
		t.Error("a build without the tag stops the helper")
	}
	built := fstest.MapFS{"00001_a.sql": {}}
	got, err := Migrations(built)
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := got.(fstest.MapFS); !ok || len(m) != 1 {
		t.Errorf("migrations %v, want the built ones", got)
	}
	if err := Delay(context.Background()); err != nil {
		t.Fatal(err)
	}
	DieLater() // returns, and the test goes on: nothing ends the process
}
