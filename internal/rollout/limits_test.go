// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"os"
	"regexp"
	"strconv"
	"testing"
	"time"
)

// TestLimitsFitTheHealthCheck: swarm takes a proxy that never becomes healthy back only after its health check has given it
// up: the start period and every try of the image's HEALTHCHECK. The rollout's limit, for one node already, must be longer,
// or a slow proxy is called failed while swarm is still working.
func TestLimitsFitTheHealthCheck(t *testing.T) {
	raw, err := os.ReadFile("../../ingress/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	of := func(flag string) string {
		m := regexp.MustCompile(`(?m)^HEALTHCHECK .*--` + flag + `=(\S+)`).FindSubmatch(raw)
		if m == nil {
			t.Fatalf("the HEALTHCHECK of ingress/Dockerfile has no --%s", flag)
		}
		return string(m[1])
	}
	length := func(flag string) time.Duration {
		d, err := time.ParseDuration(of(flag))
		if err != nil {
			t.Fatalf("--%s: %v", flag, err)
		}
		return d
	}
	retries, err := strconv.Atoi(of("retries"))
	if err != nil {
		t.Fatal(err)
	}
	gaveUp := length("start-period") + time.Duration(retries)*length("interval")
	if got := ProxySwarm + ProxyPerNode; got <= gaveUp {
		t.Errorf("the limit of a swarm proxy on one node is %v, and its health check gives it up only after %v", got, gaveUp)
	}
}

// TestLimitsOfTheAgents: the rollout waits longer for an agent than the updater that sends the message does, so that the
// updater's own word is there first.
func TestLimitsOfTheAgents(t *testing.T) {
	raw, err := os.ReadFile("../agents/updater.go")
	if err != nil {
		t.Fatal(err)
	}
	of := func(name string) time.Duration {
		m := regexp.MustCompile(name + `\s*=\s*(\d+) \* time\.(Second|Minute)`).FindSubmatch(raw)
		if m == nil {
			t.Fatalf("internal/agents/updater.go has no %s", name)
		}
		n, err := strconv.Atoi(string(m[1]))
		if err != nil {
			t.Fatal(err)
		}
		unit := time.Second
		if string(m[2]) == "Minute" {
			unit = time.Minute
		}
		return time.Duration(n) * unit
	}
	if got, updater := AgentStandalone, of("defaultStandaloneConfirm"); got <= updater {
		t.Errorf("AgentStandalone is %v, the updater waits %v", got, updater)
	}
	if got, updater := AgentSwarm+AgentPerNode, of("defaultSwarmConfirm"); got <= updater {
		t.Errorf("a swarm's agents on one node are waited for %v, the updater waits %v", got, updater)
	}
}
