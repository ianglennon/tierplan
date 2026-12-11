// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package main

import (
	"os"
	"strings"
	"testing"
)

// checkServerHealthcheck returns what is wrong with the HEALTHCHECK of a server
// Dockerfile's text, or nil when it is the one D-14 settled on: exactly one
// HEALTHCHECK, probing every second while the container starts and every 30 s
// afterwards, running the binary's own healthcheck command.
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
		"--start-period=20s",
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
// the 20 s start period the engine probes every second, so after a restart the
// swarm VIP admits the new task about a second after TierPlan answers, instead
// of at the engine's default 5 s start probe. Measured on Engine 29 in Phase 36
// (D-14): 5.0 s without the flag, 1.0 s with it. The steady 30 s interval stays,
// so a busy single-writer manager is not probed more often once it is up.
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
}
