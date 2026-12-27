// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"os"
	"testing"

	"github.com/ianglennon/tierplan/proto/testsupport"
)

// Nearly every test here starts a server with a database of its own, which flushes to disk as it migrates and writes.
// In memory the same calls cost nothing.
func TestMain(m *testing.M) { os.Exit(testsupport.RunInMemory(m.Run)) }
