// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

//go:build !selfupdatetest

// Package faults is the ways in which a test build of TierPlan can fail on purpose, for the runs of its own update on
// real engines. This is the build without the tag selfupdatetest, which every published binary is: no fault is in it.
// scripts/release-tags-check.sh holds a release to that.
package faults

import (
	"context"
	"io/fs"
)

// The faults of a server. Each is a constant, so that the compiler drops the branch it guards.
const (
	// ExitsAfterMigration is a server that applies one more migration and then ends.
	ExitsAfterMigration = false
	// DiesWhenReady is a server that applies one more migration, serves, says that it is ready and ends soon after.
	DiesWhenReady = false
	// SlowMigration is a server whose one more migration takes a long time.
	SlowMigration = false
	// NeverReady is a server that never says that it is ready.
	NeverReady = false
	// Sick is a server whose health command fails once it has said that it is ready.
	Sick = false
)

// EveryShape is a server that updates itself in one click whatever way it was installed, when the install is capable of
// it. A published build takes a plain container only, until plan 53-14 lifts that and removes this.
const EveryShape = false

// Migrations are the migrations a server applies: the ones it was built with.
func Migrations(fsys fs.FS) (fs.FS, error) { return fsys, nil }

// Delay is what a slow migration waits.
func Delay(context.Context) error { return nil }

// DieLater is called once a watched server has said that it is ready: nothing.
func DieLater() {}

// HelperStop is what an update helper is told after each of its steps: nil, nothing.
func HelperStop(string) func(string) error { return nil }
