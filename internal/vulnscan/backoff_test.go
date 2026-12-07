// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"testing"
	"time"

	"github.com/ianglennon/tierplan/proto/scanwire"
)

var backoffT0 = time.Date(2026, 12, 7, 3, 30, 0, 0, time.UTC)

func TestBackoffClasses(t *testing.T) {
	// Every code the scan wire defines is named here (the guard below keeps this list whole), together with the
	// two codes only the server gives.
	want := map[string]Class{
		// D-15 transient.
		CodeAgentGone: ClassTransient, scanwire.ErrBusy: ClassTransient, scanwire.ErrStopped: ClassTransient,
		scanwire.ErrNoSpace: ClassTransient, scanwire.ErrDBMissing: ClassTransient, scanwire.ErrScannerError: ClassTransient,
		// D-15 content-bound.
		scanwire.ErrTooLarge: ClassContent, scanwire.ErrResourceLimit: ClassContent, scanwire.ErrTimeout: ClassContent,
		scanwire.ErrResultTooLarge: ClassContent,
		// D-15 schema-bound and benign.
		scanwire.ErrDBSchema:  ClassSchema,
		scanwire.ErrImageGone: ClassBenign,
		// Codes D-15 does not list read as transient: they describe the agent or its host, not the image, and the
		// planner already keeps an item away from an agent that says so.
		scanwire.ErrScannerDigestMismatch: ClassTransient, scanwire.ErrScannerUnavailable: ClassTransient,
		scanwire.ErrDisabledByHost: ClassTransient, scanwire.ErrHostTooSmall: ClassTransient,
		scanwire.ErrSandboxMismatch: ClassTransient, scanwire.ErrInvalidRequest: ClassTransient,
		scanwire.ErrInsecureSession: ClassTransient,
		// A refusal repeats for the same content and holder, so it is backed off like a content failure (review WR-03).
		CodeBadReport: ClassContent,
		// An unknown code is transient.
		"": ClassTransient, "something_new": ClassTransient,
	}
	for code, class := range want {
		if got := ClassOf(code); got != class {
			t.Errorf("ClassOf(%q) = %v, want %v", code, got, class)
		}
	}
	// A wire code added to scanwire without a line above fails here, so ClassOf is decided for it.
	for _, code := range []string{
		scanwire.ErrResourceLimit, scanwire.ErrTimeout, scanwire.ErrTooLarge, scanwire.ErrNoSpace, scanwire.ErrImageGone,
		scanwire.ErrDBMissing, scanwire.ErrDBSchema, scanwire.ErrBusy, scanwire.ErrScannerError, scanwire.ErrResultTooLarge,
		scanwire.ErrScannerDigestMismatch, scanwire.ErrScannerUnavailable, scanwire.ErrDisabledByHost,
		scanwire.ErrHostTooSmall, scanwire.ErrSandboxMismatch, scanwire.ErrInvalidRequest, scanwire.ErrInsecureSession,
		scanwire.ErrStopped,
	} {
		if !scanwire.ValidCode(code) {
			t.Errorf("%q is not a wire code", code)
		}
		if _, ok := want[code]; !ok {
			t.Errorf("wire code %q has no expected class", code)
		}
	}
}

func TestBackoffContent(t *testing.T) {
	for _, tc := range []struct {
		attempts int
		want     time.Duration
	}{
		{1, 24 * time.Hour}, {2, 48 * time.Hour}, {3, 96 * time.Hour}, {4, 7 * 24 * time.Hour},
		{5, 7 * 24 * time.Hour}, {40, 7 * 24 * time.Hour}, {100000, 7 * 24 * time.Hour},
		{0, 24 * time.Hour}, {-3, 24 * time.Hour},
	} {
		if got := NextAttempt(scanwire.ErrTimeout, tc.attempts, backoffT0); !got.Equal(backoffT0.Add(tc.want)) {
			t.Errorf("attempts %d: next = %v, want +%v", tc.attempts, got.Sub(backoffT0), tc.want)
		}
	}
	// The other classes.
	if got := NextAttempt(scanwire.ErrBusy, 3, backoffT0); !got.Equal(backoffT0) {
		t.Errorf("a transient failure is next due at %v, want at once (%v)", got, backoffT0)
	}
	if got := NextAttempt(scanwire.ErrDBSchema, 1, backoffT0); !got.IsZero() {
		t.Errorf("a schema failure has next %v, want the zero time (the schema rule decides)", got)
	}
}

func TestBackoffDue(t *testing.T) {
	in := DueInput{
		Code: scanwire.ErrTimeout, Attempts: 1, NextAttempt: backoffT0.Add(24 * time.Hour),
		ScannerVersion: "0.76.2", CurrentScannerVersion: "0.76.2", Limits: "m=1", CurrentLimits: "m=1", Now: backoffT0,
	}
	if Due(in) {
		t.Error("a content failure is due before its next attempt")
	}
	in.Now = backoffT0.Add(24*time.Hour - time.Nanosecond)
	if Due(in) {
		t.Error("a content failure is due a moment early")
	}
	in.Now = backoffT0.Add(24 * time.Hour)
	if !Due(in) {
		t.Error("a content failure is not due at its next attempt")
	}

	transient := DueInput{Code: scanwire.ErrBusy, Attempts: 5, NextAttempt: backoffT0, Now: backoffT0}
	if !Due(transient) {
		t.Error("a transient failure is not due at the next pass")
	}
	if !Due(DueInput{Code: scanwire.ErrImageGone, Now: backoffT0}) {
		t.Error("a benign outcome is not due")
	}
	if !Due(DueInput{Now: backoffT0}) {
		t.Error("an item with no failure is not due")
	}
}

func TestBackoffReset(t *testing.T) {
	base := DueInput{
		Code: scanwire.ErrResourceLimit, Attempts: 3, NextAttempt: backoffT0.Add(96 * time.Hour),
		ScannerVersion: "0.76.2", CurrentScannerVersion: "0.76.2", Limits: "mem=512", CurrentLimits: "mem=512", Now: backoffT0,
	}
	if Due(base) {
		t.Fatal("the unchanged failure is due")
	}

	newScanner := base
	newScanner.CurrentScannerVersion = "0.77.0"
	if !Due(newScanner) {
		t.Error("a failure under scanner 0.76.2 is not due with 0.77.0")
	}
	newLimits := base
	newLimits.CurrentLimits = "mem=2048"
	if !Due(newLimits) {
		t.Error("a failure is not due after the environment's limits changed")
	}
	noLimits := base
	noLimits.CurrentLimits = ""
	if !Due(noLimits) {
		t.Error("a failure is not due after the limits were removed")
	}
	// A scanner version that is not known now resets nothing.
	unknown := base
	unknown.CurrentScannerVersion = ""
	if Due(unknown) {
		t.Error("an unknown current scanner version reset the backoff")
	}
	// The reset applies to a schema failure as well: a new scanner may read the DB.
	schema := DueInput{Code: scanwire.ErrDBSchema, ScannerVersion: "0.76.2", CurrentScannerVersion: "0.77.0", WantSchema: 2, AgentSchema: 1, Now: backoffT0}
	if !Due(schema) {
		t.Error("a schema failure is not due under a new scanner")
	}
}

func TestBackoffSchema(t *testing.T) {
	in := DueInput{Code: scanwire.ErrDBSchema, ScannerVersion: "0.77.0", CurrentScannerVersion: "0.77.0", WantSchema: 2, AgentSchema: 1, Now: backoffT0}
	if Due(in) {
		t.Error("a schema failure is due while the agent's schema differs")
	}
	in.AgentSchema = 0
	if Due(in) {
		t.Error("a schema failure is due while no agent reports a schema")
	}
	in.AgentSchema = 3
	if Due(in) {
		t.Error("a schema failure is due for a newer schema than the scanner reads")
	}
	in.AgentSchema = 2
	if !Due(in) {
		t.Error("a schema failure is not due once an agent reports the matching schema")
	}
	// No schema is expected, none is matched.
	in.WantSchema, in.AgentSchema = 0, 0
	if Due(in) {
		t.Error("a schema failure is due when neither side names a schema")
	}
}

func TestBackoffOnDemand(t *testing.T) {
	for _, in := range []DueInput{
		{Code: scanwire.ErrTimeout, Attempts: 4, NextAttempt: backoffT0.Add(7 * 24 * time.Hour), Now: backoffT0},
		{Code: scanwire.ErrDBSchema, WantSchema: 2, AgentSchema: 1, Now: backoffT0},
		{Code: scanwire.ErrBusy, NextAttempt: backoffT0.Add(time.Hour), Now: backoffT0},
	} {
		if Due(in) && in.Code != scanwire.ErrBusy {
			t.Fatalf("%s is due without IgnoreBackoff", in.Code)
		}
		in.IgnoreBackoff = true
		if !Due(in) {
			t.Errorf("%s is not due for an on-demand scan", in.Code)
		}
	}
}
