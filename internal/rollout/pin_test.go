// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestScannerPinIsTheAgents: the pin that the server expects is the one the agents of this release are built with (D-21).
// The server cannot import the agent's module, so the constant is held to the agent's file.
func TestScannerPinIsTheAgents(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "agent", "internal", "scan", "pin", "scanner.pin.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Repository  string `json:"repository"`
		IndexDigest string `json:"indexDigest"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if file.Repository != "ghcr.io/ianglennon/tierplan-scanner" {
		t.Errorf("the agent pins %q, which is not TierPlan's scanner", file.Repository)
	}
	if file.IndexDigest == "" || ScannerDigest != file.IndexDigest {
		t.Errorf("the server expects the scanner %q and the agent is built with %q: a new scanner pin changes "+
			"internal/rollout/pin.go and agent/internal/scan/pin/scanner.pin.json together", ScannerDigest, file.IndexDigest)
	}
}

// TestScannerVerdict: a reported digest matches, differs or is not there, and a version that is not a release is not
// compared, since a development build may be told to use another scanner.
func TestScannerVerdict(t *testing.T) {
	other := digestA
	for name, c := range map[string]struct {
		version, reported string
		want              pinVerdict
	}{
		"the pinned one":                  {"v0.5.1", ScannerDigest, pinMatches},
		"another one":                     {"v0.5.1", other, pinDiffers},
		"none reported":                   {"v0.5.1", "", pinNotReported},
		"a version without its v":         {"0.5.1", other, pinDiffers},
		"a prerelease":                    {"v0.6.0-rc.1", other, pinDiffers},
		"a development build":             {"dev", other, pinMatches},
		"a snapshot build":                {"v0.5.1-snapshot-0123abc", other, pinMatches},
		"edge":                            {"edge", other, pinMatches},
		"a development build with none":   {"dev", "", pinNotReported},
		"a snapshot build without digest": {"0.5.1-snapshot-0123abc", "", pinNotReported},
	} {
		t.Run(name, func(t *testing.T) {
			if got := scannerVerdict(c.version, c.reported); got != c.want {
				t.Errorf("scannerVerdict(%q, %q) = %d, want %d", c.version, c.reported, got, c.want)
			}
		})
	}
}
