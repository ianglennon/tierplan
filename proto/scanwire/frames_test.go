// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scanwire

import "testing"

// allCodes is every error code the scan stream defines. The test below fails when
// a code is added to frames.go without being added here and to ValidCode.
var allCodes = []string{
	ErrResourceLimit, ErrTimeout, ErrTooLarge, ErrNoSpace, ErrImageGone,
	ErrDBMissing, ErrDBSchema, ErrBusy, ErrScannerError, ErrResultTooLarge,
	ErrScannerDigestMismatch, ErrScannerUnavailable, ErrDisabledByHost,
	ErrHostTooSmall, ErrSandboxMismatch, ErrInvalidRequest, ErrInsecureSession, ErrStopped,
}

func TestValidCodeAcceptsExactlyTheDefinedCodes(t *testing.T) {
	if len(allCodes) != 18 {
		t.Fatalf("%d codes, want 18", len(allCodes))
	}
	seen := map[string]bool{}
	for _, c := range allCodes {
		if c == "" || seen[c] {
			t.Errorf("code %q is empty or defined twice", c)
		}
		seen[c] = true
		if !ValidCode(c) {
			t.Errorf("ValidCode(%q) = false", c)
		}
	}
	for _, bad := range []string{"", "ok", "clean", "RESOURCE_LIMIT", "resource_limit ", " timeout", "remove_failed", "unknown"} {
		if ValidCode(bad) {
			t.Errorf("ValidCode(%q) = true", bad)
		}
	}
}

func TestCodeStringsAreTheWireValues(t *testing.T) {
	want := map[string]string{
		ErrResourceLimit: "resource_limit", ErrTimeout: "timeout", ErrTooLarge: "too_large", ErrNoSpace: "no_space",
		ErrImageGone: "image_gone", ErrDBMissing: "db_missing", ErrDBSchema: "db_schema", ErrBusy: "busy",
		ErrScannerError: "scanner_error", ErrResultTooLarge: "result_too_large",
		ErrScannerDigestMismatch: "scanner_digest_mismatch", ErrScannerUnavailable: "scanner_unavailable",
		ErrDisabledByHost: "disabled_by_host", ErrHostTooSmall: "host_too_small", ErrSandboxMismatch: "sandbox_mismatch",
		ErrInvalidRequest: "invalid_request", ErrInsecureSession: "insecure_session", ErrStopped: "stopped",
	}
	for got, w := range want {
		if got != w {
			t.Errorf("code %q, want %q", got, w)
		}
	}
	for name, got := range map[string]string{
		TypeScanRequest: "scan_request", TypeScanAccepted: "scan_accepted", TypeScanProgress: "scan_progress",
		TypeScanResult: "scan_result", TypeScanOff: "scan_off", TypeScanOffResult: "scan_off_result",
	} {
		if name != got {
			t.Errorf("frame type %q, want %q", name, got)
		}
	}
}

func TestValidOffCode(t *testing.T) {
	for _, ok := range []string{OffErrRemoveFailed, ErrInsecureSession} {
		if !ValidOffCode(ok) {
			t.Errorf("ValidOffCode(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", ErrTimeout, ErrStopped, ErrScannerError, "REMOVE_FAILED", "ok"} {
		if ValidOffCode(bad) {
			t.Errorf("ValidOffCode(%q) = true", bad)
		}
	}
}

// TestTrailerErrorsAreASubsetOfCodes pins the six codes the wrapper may put in a
// trailer. Each must be a defined code, so the agent can pass it on unchanged.
func TestTrailerErrorsAreASubsetOfCodes(t *testing.T) {
	trailer := []string{ErrTimeout, ErrTooLarge, ErrNoSpace, ErrDBMissing, ErrDBSchema, ErrScannerError}
	for _, c := range trailer {
		if !ValidCode(c) {
			t.Errorf("trailer error %q is not a defined code", c)
		}
	}
	// A code only the agent can decide never comes from the wrapper.
	for _, c := range []string{ErrBusy, ErrScannerDigestMismatch, ErrInsecureSession, ErrStopped, ErrImageGone} {
		for _, tc := range trailer {
			if c == tc {
				t.Errorf("%q is an agent-only code listed as a trailer error", c)
			}
		}
	}
}

func TestInsecureSessionMatchesTheUpdateCode(t *testing.T) {
	// proto/wire.UpdateErrInsecureSession has the same string; scanwire does not
	// import wire, so the value is pinned here and in wire's frozen test.
	if ErrInsecureSession != "insecure_session" {
		t.Fatalf("ErrInsecureSession = %q", ErrInsecureSession)
	}
}
