// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package main

import (
	"os"
	"strings"
	"testing"
)

// TestDockerfileHealthcheck fails when the image's health check is not the one
// D-41 decided: one HEALTHCHECK in the shipped stage that runs the binary itself.
func TestDockerfileHealthcheck(t *testing.T) {
	raw, err := os.ReadFile("../../Dockerfile")
	if err != nil {
		t.Fatalf("read the Dockerfile: %v", err)
	}

	var checks []string
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "FROM "):
			checks = nil // only the last stage is shipped
		case strings.HasPrefix(line, "HEALTHCHECK "):
			checks = append(checks, line)
		}
	}
	if len(checks) != 1 {
		t.Fatalf("the final stage has %d HEALTHCHECK lines, want 1: without it swarm takes an agent that cannot connect for healthy and replaces every node (D-41)", len(checks))
	}

	options, command, found := strings.Cut(strings.TrimPrefix(checks[0], "HEALTHCHECK "), " CMD ")
	if want := `["/usr/local/bin/tierplan-agent","healthcheck"]`; !found || command != want {
		t.Errorf("the health check command is %q, want %s in exec form: the image has no shell", command, want)
	}

	got := map[string]string{}
	for _, f := range strings.Fields(options) {
		k, v, _ := strings.Cut(f, "=")
		got[k] = v
	}
	if _, ok := got["--start-interval"]; ok {
		t.Error("the HEALTHCHECK has --start-interval, which Engine 24 does not know: the image must stay usable there (D-41)")
	}
	if got["--start-period"] != "3m" {
		t.Errorf("--start-period=%s, want 3m: an agent gets that long to connect before swarm counts a failure and rolls back (D-41)", got["--start-period"])
	}
	for k, want := range map[string]string{"--retries": "3", "--interval": "5s", "--timeout": "5s"} {
		if got[k] != want {
			t.Errorf("%s=%s, want %s (D-41)", k, got[k], want)
		}
	}
}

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
