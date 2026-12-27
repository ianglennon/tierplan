// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

//go:build selfupdatetest

// Package faults is the ways in which a test build of TierPlan can fail on purpose.
package faults

import (
	"context"
	"io/fs"
	"time"
)

var (
	// Server is the fault of the server, set with -ldflags -X.
	Server = ""

	ExitsAfterMigration, SlowMigration, NeverReady, Sick bool
)

const (
	HelperStopEnv = "TIERPLAN_SELFUPDATE_TEST_STOP"
	ExtraVersion  = 99999
	SlowFor       = 0
)

var (
	// Timer is how the slow migration waits.
	Timer = time.After
	hold  = func() {}
)

func choose(string) error { return nil }

func Migrations(fsys fs.FS) (fs.FS, error) { return fsys, nil }

func Delay(context.Context) error { return nil }

func HelperStop(string) func(string) error { return nil }
