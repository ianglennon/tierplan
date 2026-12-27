// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

//go:build !linux

package testsupport

// RunInMemory runs the tests of a package. Only on Linux does it move their temporary folders to memory first
// (memtmp_linux.go).
func RunInMemory(run func() int) int { return run() }
