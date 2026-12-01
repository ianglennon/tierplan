// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"os"
	"testing"

	"github.com/ianglennon/tierplan/proto/scantest"
)

// TestMain lets a test launch the fake scanner as a subprocess of this test
// binary (scantest.Command): the helper-process hook answers instead of the tests.
func TestMain(m *testing.M) {
	scantest.MaybeRunFake()
	os.Exit(m.Run())
}
