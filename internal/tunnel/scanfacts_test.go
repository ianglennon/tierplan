// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package tunnel_test

import (
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ianglennon/tierplan/proto/wire"
)

// The scan facts of a handshake are made safe once, when the server accepts it
// (SV-05): what wire.ScanFacts documents is what the session holds.

func TestScanFactsAreCleanedWhenTheHelloIsAccepted(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("é", wire.MaxScanFactText) // two bytes a character
	sent := &wire.ScanFacts{
		V: -3, Scanner: "tri\x1bvy", ScannerVersion: long, ScannerDigest: "sha256:\x00a\u202eb\u200bc\x7f",
		DB: "maybe", DBSchema: -1, DBUpdatedAt: "yesterday",
		State: "on_fire", Reason: "because\n", Container: true, Volume: true,
		Limits: wire.ScanLimits{MemoryBytes: -1, NanoCPUs: -2, Concurrency: -3, MaxImageBytes: -4, BudgetSeconds: -5},
	}
	_, _, s := scanAgent(t, sent, nil, nil)
	got := s.Facts.Scan
	if got == nil {
		t.Fatal("the session holds no scan facts")
	}
	want := wire.ScanFacts{
		V: 0, Scanner: "trivy", ScannerVersion: strings.Repeat("é", wire.MaxScanFactText/2), ScannerDigest: "sha256:abc",
		DB: wire.ScanDBUnknown, DBSchema: 0, DBUpdatedAt: "",
		State: wire.ScanStateUnavailable, Reason: "", Container: true, Volume: true,
	}
	if !reflect.DeepEqual(*got, want) {
		t.Fatalf("session scan facts =\n%+v\nwant\n%+v", *got, want)
	}
	if !utf8.ValidString(got.ScannerVersion) || len(got.ScannerVersion) > wire.MaxScanFactText {
		t.Errorf("ScannerVersion %q is not valid UTF-8 within %d bytes", got.ScannerVersion, wire.MaxScanFactText)
	}
}

func TestValidScanFactsPassThroughUnchanged(t *testing.T) {
	t.Parallel()
	sent := &wire.ScanFacts{
		V: wire.ScanProtoVersion, Scanner: "trivy", ScannerVersion: "0.76.2", ScannerDigest: "sha256:" + strings.Repeat("a", 64),
		DB: wire.ScanDBPresent, DBSchema: 2, DBUpdatedAt: "2026-11-30T18:59:40Z",
		State: wire.ScanStateUnavailable, Reason: wire.ScanReasonHostTooSmall, Container: true,
		Limits: wire.ScanLimits{MemoryBytes: 512 << 20, NanoCPUs: 1e9, Concurrency: 1, MaxImageBytes: 4 << 30, BudgetSeconds: 600},
	}
	want := *sent
	_, _, s := scanAgent(t, sent, nil, nil)
	if got := s.Facts.Scan; got == nil || !reflect.DeepEqual(*got, want) {
		t.Fatalf("session scan facts = %+v, want them as sent: %+v", got, want)
	}
}
