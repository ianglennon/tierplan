// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dbwire

import (
	"slices"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/proto/scanwire"
)

// allCodes is every error code the DB stream defines. The test below fails when a
// code is added to frames.go without being added here and to ValidCode.
var allCodes = []string{
	ErrFetchFailed, ErrDigestMismatch, ErrTruncated, ErrBadLayout, ErrSizeOutOfBand,
	ErrWrongSchema, ErrOlderBuild, ErrBadDBFile, ErrSignatureInvalid, ErrNoSpace,
	ErrBusy, ErrInsecureSession, ErrInvalidOffer, ErrScannerUnavailable,
	ErrDisabledByHost, ErrStopped, ErrInstallFailed, ErrProtocol,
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
	for _, bad := range []string{"", "ok", "NO_SPACE", "no_space ", " busy", "timeout", "unknown"} {
		if ValidCode(bad) {
			t.Errorf("ValidCode(%q) = true", bad)
		}
	}
}

func TestMirrorCodesAreTheD15CodesInOrder(t *testing.T) {
	want := []string{
		"fetch_failed", "digest_mismatch", "truncated", "bad_layout", "size_out_of_band",
		"wrong_schema", "older_build", "bad_db_file", "signature_invalid", "no_space",
	}
	if got := MirrorCodes(); !slices.Equal(got, want) {
		t.Fatalf("MirrorCodes() = %v, want %v", got, want)
	}
	for _, c := range MirrorCodes() {
		if !ValidCode(c) {
			t.Errorf("mirror code %q is not a valid code", c)
		}
	}
	// The result is a fresh slice: a caller cannot change the frozen set.
	MirrorCodes()[0] = "changed"
	if MirrorCodes()[0] != "fetch_failed" {
		t.Error("MirrorCodes shares its slice between calls")
	}
}

func TestCodeAndTypeStringsAreTheWireValues(t *testing.T) {
	for _, p := range [][2]string{
		{ErrBusy, "busy"}, {ErrInsecureSession, "insecure_session"}, {ErrInvalidOffer, "invalid_offer"},
		{ErrScannerUnavailable, "scanner_unavailable"}, {ErrDisabledByHost, "disabled_by_host"},
		{ErrStopped, "stopped"}, {ErrInstallFailed, "install_failed"}, {ErrProtocol, "protocol"},
		{TypeOffer, "db_offer"}, {TypeHave, "db_have"}, {TypeChunk, "db_chunk"}, {TypeEnd, "db_end"},
		{TypeInstalled, "db_installed"}, {TypeCancel, "db_cancel"}, {TypeErr, "db_err"},
		{CancelStopped, "stopped"}, {CancelSuperseded, "superseded"}, {CancelScanOff, "scan_off"},
		{CmdStatus, "db-status"}, {CmdReceive, "db-receive"}, {CmdInstall, "db-install"},
	} {
		if p[0] != p[1] {
			t.Errorf("value %q, want %q", p[0], p[1])
		}
	}
}

// The agent refuses an insecure session with the same string on both streams, so
// the server maps one string.
func TestInsecureSessionMatchesTheScanCode(t *testing.T) {
	if ErrInsecureSession != scanwire.ErrInsecureSession {
		t.Fatalf("dbwire %q, scanwire %q", ErrInsecureSession, scanwire.ErrInsecureSession)
	}
}

func TestValidDigest(t *testing.T) {
	good := "sha256:" + strings.Repeat("0123456789abcdef", 4)
	if !ValidDigest(good) {
		t.Fatalf("ValidDigest(%q) = false", good)
	}
	for name, bad := range map[string]string{
		"empty":      "",
		"uppercase":  "sha256:" + strings.Repeat("A", 64),
		"short":      "sha256:" + strings.Repeat("a", 63),
		"long":       "sha256:" + strings.Repeat("a", 65),
		"no prefix":  strings.Repeat("a", 64),
		"sha512":     "sha512:" + strings.Repeat("a", 128),
		"not hex":    "sha256:" + strings.Repeat("g", 64),
		"traversal":  "sha256:../" + strings.Repeat("a", 61),
		"newline":    good + "\n",
		"leading sp": " " + good,
	} {
		if ValidDigest(bad) {
			t.Errorf("ValidDigest(%s) = true", name)
		}
	}
}

func TestPreflightNeed(t *testing.T) {
	const size = 150480559
	const gib = int64(1) << 30
	const mib = int64(1) << 20
	if got, want := PreflightNeed(size, 0), size+5*gib/2+512*mib; got != want {
		t.Errorf("PreflightNeed(size, 0) = %d, want %d", got, want)
	}
	if got, want := PreflightNeed(size, gib), size+2*gib+512*mib; got != want {
		t.Errorf("PreflightNeed(size, 1 GiB) = %d, want %d", got, want)
	}
}
