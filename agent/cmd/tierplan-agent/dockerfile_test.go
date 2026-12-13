// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package main

import (
	"os"
	"strings"
	"testing"
)

// TestAgentDockerfileShipsLicenceAndNotice fails when the agent image stops labelling itself
// Apache-2.0 or stops copying TierPlan's LICENSE and NOTICE into the final stage (D-03, D-06).
// The check is textual: the files must come from the build context root, which goreleaser
// (extra_files) and make edge-context both fill.
func TestAgentDockerfileShipsLicenceAndNotice(t *testing.T) {
	raw, err := os.ReadFile("../../Dockerfile")
	if err != nil {
		t.Fatalf("read the Dockerfile: %v", err)
	}
	text := string(raw)

	if !strings.Contains(text, `org.opencontainers.image.licenses="Apache-2.0"`) {
		t.Errorf(`the Dockerfile lacks the label org.opencontainers.image.licenses="Apache-2.0"`)
	}

	lastFrom, copyAt := -1, -1
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "FROM ") {
			lastFrom = i
		}
		if line == "COPY LICENSE NOTICE /licenses/tierplan/" {
			copyAt = i
		}
	}
	if lastFrom < 0 {
		t.Fatal("the Dockerfile has no FROM line")
	}
	if copyAt < 0 {
		t.Fatal("the Dockerfile lacks COPY LICENSE NOTICE /licenses/tierplan/")
	}
	if copyAt < lastFrom {
		t.Errorf("COPY LICENSE NOTICE /licenses/tierplan/ is at line %d, before the last FROM at line %d, so it is not in the shipped stage", copyAt+1, lastFrom+1)
	}
}
