// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"os"
	"testing"

	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The helper flushes every step, file and folder it writes, as it has to, and each scene of these tests goes through many
// of them: on a disk that was nearly all of the package's time. In memory the same calls cost nothing.
func TestMain(m *testing.M) { os.Exit(testsupport.RunInMemory(m.Run)) }
