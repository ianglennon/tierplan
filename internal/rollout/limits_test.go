// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"fmt"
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

// lengthIn is the duration constant name of a source file, which this package cannot import.
func lengthIn(t *testing.T, file, name string) time.Duration {
	t.Helper()
	raw, err := os.ReadFile(file) //nolint:gosec // G304: a source file of this repository, named by the test
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`\b` + name + `\s*=\s*(\d+) \* time\.(Second|Minute)`).FindSubmatch(raw)
	if m == nil {
		t.Fatalf("%s has no %s", file, name)
	}
	n, err := strconv.Atoi(string(m[1]))
	if err != nil {
		t.Fatal(err)
	}
	if string(m[2]) == "Minute" {
		return time.Duration(n) * time.Minute
	}
	return time.Duration(n) * time.Second
}

// TestLimitsOfTheAgents: the rollout waits longer for an agent than the updater that sends the message does, so that the
// updater's own word is there first.
func TestLimitsOfTheAgents(t *testing.T) {
	const updater = "../agents/updater.go"
	if got, confirm := AgentStandaloneBack, lengthIn(t, updater, "defaultStandaloneConfirm"); got <= confirm {
		t.Errorf("AgentStandaloneBack is %v, the updater waits %v", got, confirm)
	}
	if got, confirm := AgentSwarm+AgentPerNode, lengthIn(t, updater, "defaultSwarmConfirm"); got <= confirm {
		t.Errorf("a swarm's agents on one node are waited for %v, the updater waits %v", got, confirm)
	}
}

// TestLimitsCoverThePull: on a standalone host the image is pulled within the limit. An agent on a slow line would else be
// called failed and update itself all the same minutes later, and a proxy be called failed while it is brought up.
func TestLimitsCoverThePull(t *testing.T) {
	const updater = "../agents/updater.go"
	pull := lengthIn(t, "../../agent/internal/selfmaint/selfmaint.go", "updateTimeout")
	if confirm := lengthIn(t, updater, "defaultStandaloneConfirm"); AgentStandalone <= pull+confirm {
		t.Errorf("AgentStandalone is %v; the agent pulls for up to %v and then has %v to be confirmed", AgentStandalone, pull, confirm)
	}
	if pull := lengthIn(t, "../stackops/prepull.go", "pullTimeout"); ProxyPull != pull {
		t.Errorf("ProxyPull is %v, a deploy pulls for up to %v", ProxyPull, pull)
	}
}

// TestLimitsFitWhatWasMeasured holds every limit that a rollout which goes well runs against to the times the rollout run
// took on a dev swarm of four nodes and a standalone host (make rollout-smoke, on Engine 29), each the longest seen, from
// the rows' own times. A limit is at least four times its time, so that a slower host is not called failed: also on a
// swarm of 20 nodes, for which the measured time is taken as much longer as there are more nodes. None is longer than a
// broken part may be left unsaid: for a swarm, the proxies' limit, which outlasts their health check, and for a host of
// its own the five minutes of its proxy, to which its agent adds the pull of the image, which nobody else can see end.
// BusyFor and PutBackRetryFor are not here: a run that goes well has nothing to wait for that they bound.
func TestLimitsFitWhatWasMeasured(t *testing.T) {
	const host = 5 * time.Minute
	type limit struct {
		wait                  string
		measured, limit, most time.Duration
	}
	waits := []limit{
		{"a part's write, from its opening (NotWrittenFor)", 100 * time.Millisecond, NotWrittenFor, host},
		{"a node to take the virtual IP over (KeepalivedBefore)", 100 * time.Millisecond, KeepalivedBefore, host},
		{"the proxy of a standalone host, from the write", 15 * time.Second, ProxyStandalone, host},
		{"the agent of a standalone host, from the message to it back", 3 * time.Second, AgentStandalone, 10*time.Minute + host},
		{"the way back of the agent of a standalone host", 3 * time.Second, AgentStandaloneBack, host},
	}
	for _, nodes := range []time.Duration{4, 20} {
		on, most := fmt.Sprintf(" on %d nodes", nodes), ProxySwarm+nodes*ProxyPerNode
		waits = append(waits,
			limit{"the proxies of a swarm, from the write," + on, nodes * 119 * time.Second / 4, ProxySwarm + nodes*ProxyPerNode, most},
			limit{"the virtual IP, from the write to one holder and one standby," + on, nodes * 76 * time.Second / 4, KeepalivedAfter + nodes*KeepalivedPerNode, most},
			limit{"the agents of a swarm, from the message to all back," + on, nodes * 83 * time.Second / 4, AgentSwarm + nodes*AgentPerNode, most},
		)
	}
	for _, w := range waits {
		if w.limit < 4*w.measured {
			t.Errorf("%s: measured %v, and the limit %v is under four times that", w.wait, w.measured, w.limit)
		}
		if w.limit > w.most {
			t.Errorf("%s: the limit %v is longer than the %v a broken one may go unsaid", w.wait, w.limit, w.most)
		}
	}
}
