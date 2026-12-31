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

// TestLimitsFitWhatWasMeasured holds every limit that a rollout which goes well runs against to the times the rollout run
// took on a dev swarm of four nodes and a standalone host (make rollout-smoke, on Engine 29), each the longest seen, from
// the rows' own times. A limit is at least four times its time, so that a slower host is not called failed. None is longer
// than a broken part may be left unsaid: for a swarm, the proxies' limit, which outlasts their health check, and for a
// host of its own, the five minutes of its proxy. BusyFor and PutBackRetryFor are not here: a run that goes well has
// nothing to wait for that they bound.
func TestLimitsFitWhatWasMeasured(t *testing.T) {
	const nodes = 4
	const swarm, host = 15*time.Minute + nodes*2*time.Minute, 5 * time.Minute
	for _, w := range []struct {
		wait                  string
		measured, limit, most time.Duration
	}{
		{"a part's write, from its opening (NotWrittenFor)", 100 * time.Millisecond, NotWrittenFor, host},
		{"a node to take the virtual IP over (KeepalivedBefore)", 100 * time.Millisecond, KeepalivedBefore, host},
		{"the proxies of a swarm, from the write", 112 * time.Second, ProxySwarm + nodes*ProxyPerNode, swarm},
		{"the proxy of a standalone host, from the write", 23 * time.Second, ProxyStandalone, host},
		{"the virtual IP, from the write to one holder and one standby", 76 * time.Second, KeepalivedAfter + nodes*KeepalivedPerNode, swarm},
		{"the agents of a swarm, from the message to all back", 83 * time.Second, AgentSwarm + nodes*AgentPerNode, swarm},
		{"the agent of a standalone host, from the message to it back", 3 * time.Second, AgentStandalone, host},
	} {
		if w.limit < 4*w.measured {
			t.Errorf("%s: measured %v, and the limit %v is under four times that", w.wait, w.measured, w.limit)
		}
		if w.limit > w.most {
			t.Errorf("%s: the limit %v is longer than the %v a broken one may go unsaid", w.wait, w.limit, w.most)
		}
	}
}
