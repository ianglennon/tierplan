// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/selfupdate/helper"
)

// checkServerHealthcheck returns what is wrong with the HEALTHCHECK of a server
// Dockerfile's text, or nil when it is the one D-14 and D-45 settled on: exactly
// one HEALTHCHECK, probing every second while the container starts, counting no
// failure before 35 minutes, probing every 30 s after the first success, and
// running the binary's own healthcheck command.
func checkServerHealthcheck(text string) []string {
	var problems []string
	// A Dockerfile continues a line with a trailing backslash, so join before matching.
	joined := strings.ReplaceAll(text, "\\\n", " ")
	var checks []string
	for _, line := range strings.Split(joined, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "HEALTHCHECK ") {
			checks = append(checks, strings.Join(strings.Fields(line), " "))
		}
	}
	if len(checks) != 1 {
		return []string{"the Dockerfile must have exactly one HEALTHCHECK line"}
	}
	check := checks[0]
	for _, flag := range []string{
		"--interval=30s",
		"--timeout=5s",
		"--start-period=35m",
		"--start-interval=1s",
		"--retries=3",
	} {
		if !hasWord(check, flag) {
			problems = append(problems, "the HEALTHCHECK lacks "+flag)
		}
	}
	const command = `CMD ["/usr/local/bin/tierplan", "healthcheck"]`
	if !strings.HasSuffix(check, command) {
		problems = append(problems, "the HEALTHCHECK command is not "+command)
	}
	return problems
}

// hasWord reports whether flag is one of the space-separated words of s.
func hasWord(s, flag string) bool {
	for _, w := range strings.Fields(s) {
		if w == flag {
			return true
		}
	}
	return false
}

// TestServerDockerfileHealthcheck pins the server image's HEALTHCHECK. During
// the start period the engine probes every second until the first success, so
// after a restart the swarm VIP admits the new task about a second after
// TierPlan answers, instead of at the engine's default 5 s start probe. Measured
// on Engine 29 in Phase 36 (D-14): 5.0 s without the flag, 1.0 s with it. The
// start period itself is 35 minutes, so that swarm does not replace a new
// version that is still migrating (D-45). The steady 30 s interval stays, so a
// busy single-writer manager is not probed more often once it is up.
func TestServerDockerfileHealthcheck(t *testing.T) {
	raw, err := os.ReadFile("../../Dockerfile")
	if err != nil {
		t.Fatalf("read the Dockerfile: %v", err)
	}
	text := string(raw)
	for _, p := range checkServerHealthcheck(text) {
		t.Error(p)
	}

	// The same matcher must reject the line without the start interval, or the
	// test above would pass on a Dockerfile that lost it.
	seeded := strings.Replace(text, " --start-interval=1s", "", 1)
	if seeded == text {
		t.Fatal("the seeded copy changed nothing; the Dockerfile has no --start-interval=1s to remove")
	}
	problems := checkServerHealthcheck(seeded)
	if len(problems) != 1 || !strings.Contains(problems[0], "--start-interval=1s") {
		t.Errorf("the matcher on a Dockerfile without the start interval = %v, want one problem naming --start-interval=1s", problems)
	}

	// And the start period of before D-45.
	seeded = strings.Replace(text, "--start-period=35m", "--start-period=20s", 1)
	if seeded == text {
		t.Fatal("the seeded copy changed nothing; the Dockerfile has no --start-period=35m to replace")
	}
	problems = checkServerHealthcheck(seeded)
	if len(problems) != 1 || !strings.Contains(problems[0], "--start-period=35m") {
		t.Errorf("the matcher on a Dockerfile with a start period of 20 s = %v, want one problem naming --start-period=35m", problems)
	}
}

// startPeriod is the start period that the HEALTHCHECK of a Dockerfile's text names.
func startPeriod(t *testing.T, text string) time.Duration {
	t.Helper()
	joined := strings.ReplaceAll(text, "\\\n", " ")
	for _, line := range strings.Split(joined, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "HEALTHCHECK ") {
			continue
		}
		for _, word := range strings.Fields(line) {
			if value, ok := strings.CutPrefix(word, "--start-period="); ok {
				d, err := time.ParseDuration(value)
				if err != nil {
					t.Fatalf("the start period %q: %v", value, err)
				}
				return d
			}
		}
	}
	t.Fatal("the Dockerfile's HEALTHCHECK has no --start-period")
	return 0
}

// An update gives the new version helper.ReadyLimit to migrate and say that it is ready. Swarm replaces a task whose
// health check has failed once the start period is over, so the period must be the longer of the two, also for the
// largest database (D-45).
func TestStartPeriodIsAboveTheReadyLimit(t *testing.T) {
	raw, err := os.ReadFile("../../Dockerfile")
	if err != nil {
		t.Fatalf("read the Dockerfile: %v", err)
	}
	longest := helper.ReadyLimit(math.MaxInt64)
	if period := startPeriod(t, string(raw)); period <= longest {
		t.Errorf("the start period is %s, want more than %s, the longest time an update gives a new version", period, longest)
	}
}

// TestServerDockerfileShipsLicenceAndNotice pins what makes the server image
// carry TierPlan's own licence (LIC-03, HDR-02): the Apache-2.0 label, and the
// COPY of LICENSE and NOTICE into /licenses/tierplan/ in the final stage.
func TestServerDockerfileShipsLicenceAndNotice(t *testing.T) {
	raw, err := os.ReadFile("../../Dockerfile")
	if err != nil {
		t.Fatalf("read the Dockerfile: %v", err)
	}
	text := string(raw)
	if !strings.Contains(text, `org.opencontainers.image.licenses="Apache-2.0"`) {
		t.Error(`the LABEL lacks org.opencontainers.image.licenses="Apache-2.0"`)
	}
	const copyLine = "COPY LICENSE NOTICE /licenses/tierplan/"
	lines := strings.Split(text, "\n")
	lastFrom, copyAt := -1, -1
	for i, line := range lines {
		switch {
		case strings.HasPrefix(line, "FROM "):
			lastFrom = i
		case strings.TrimSpace(line) == copyLine:
			copyAt = i
		}
	}
	switch {
	case copyAt < 0:
		t.Errorf("the Dockerfile has no line %q", copyLine)
	case lastFrom < 0 || copyAt < lastFrom:
		t.Errorf("the line %q must come after the last FROM line", copyLine)
	}
}

// TestRepositoryLicenceAndNotice pins the repository's LICENSE to the Apache
// License 2.0 text and its NOTICE to the copyright header (LIC-01, LIC-02), so a
// later edit of either fails make test-go.
func TestRepositoryLicenceAndNotice(t *testing.T) {
	licence, err := os.ReadFile("../../LICENSE")
	if err != nil {
		t.Fatalf("read LICENSE: %v", err)
	}
	const apacheSHA256 = "cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30"
	sum := sha256.Sum256(licence)
	if got := hex.EncodeToString(sum[:]); got != apacheSHA256 {
		t.Errorf("sha256 of LICENSE = %s, want the Apache License 2.0 text (%s)", got, apacheSHA256)
	}

	raw, err := os.ReadFile("../../NOTICE")
	if err != nil {
		t.Fatalf("read NOTICE: %v", err)
	}
	notice := string(raw)
	lines := strings.Split(notice, "\n")
	if len(lines) < 3 {
		t.Fatalf("NOTICE has %d lines, want at least 3", len(lines))
	}
	if lines[0] != "TierPlan" {
		t.Errorf("NOTICE line 1 = %q, want %q", lines[0], "TierPlan")
	}
	if lines[1] != "Copyright 2026 The TierPlan Authors" {
		t.Errorf("NOTICE line 2 = %q, want %q", lines[1], "Copyright 2026 The TierPlan Authors")
	}
	if lines[2] != "" {
		t.Errorf("NOTICE line 3 = %q, want an empty line", lines[2])
	}
	if !strings.HasSuffix(notice, "\n") || strings.HasSuffix(notice, "\n\n") {
		t.Error("NOTICE must end with exactly one newline")
	}
	if strings.Contains(strings.ToLower(notice), "gpl") {
		t.Error("NOTICE names a copyleft licence (contains \"gpl\")")
	}
}
