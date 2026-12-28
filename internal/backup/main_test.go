// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package backup

import (
	"os"
	"testing"

	"github.com/ianglennon/tierplan/proto/testsupport"
)

// Snapshots, restores and put-backs flush what they write, and their tests make many of them. In memory the same calls
// cost nothing; on a disk they were most of the package's time.
func TestMain(m *testing.M) { os.Exit(testsupport.RunInMemory(m.Run)) }
