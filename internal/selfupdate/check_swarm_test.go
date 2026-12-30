// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"context"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/engine"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// quorumGone is a swarm without a leader, as a manager sees it: /info still says that it controls the swarm, with an
// error beside it, and the questions about the cluster are not answered.
func quorumGone(in *install) {
	in.engine.QuorumLost = true
	in.engine.SwarmError = "rpc error: code = Unknown desc = The swarm does not have a leader."
}

// ownNode changes the entry of the server's node in the swarm's list.
func ownNode(state, availability string) func(*install) {
	return func(in *install) {
		in.engine.NodeRows[0].State, in.engine.NodeRows[0].Availability = state, availability
	}
}

// updating gives the server's service an update status.
func updating(state string) func(*install) {
	return func(in *install) { in.engine.ServiceRows[0].UpdateState = state }
}

// movedOn writes another image into the service, as a deploy that swarm paused does: the server goes on running the
// task of the template before it.
func movedOn(in *install) { in.engine.ServiceRows[0].Image = "ghcr.io/ianglennon/tierplan:0.6.0" }

// swarmCheckOf is the swarm check of an answer.
func swarmCheckOf(t *testing.T, p Preflight) Check {
	t.Helper()
	i := slices.IndexFunc(p.Checks, func(c Check) bool { return c.ID == SwarmCheck })
	if i < 0 {
		t.Fatalf("there is no swarm check: %+v", p.Checks)
	}
	return p.Checks[i]
}

// The swarm check says whether swarm could carry the update out now: it needs a leader, this node ready and active,
// and no update of the service running. The worst reason is the one told (D-13).
func TestSwarmCheck(t *testing.T) {
	passed := Check{ID: SwarmCheck, State: Passed}
	failed := func(reason CheckReason, node, service string) Check {
		return Check{ID: SwarmCheck, State: Failed, Reason: reason, Node: node, Service: service}
	}
	notChecked := Check{ID: SwarmCheck, State: NotChecked, Reason: CheckEngineNoAnswer}
	notReady := failed(CheckNodeNotReady, "node-1", "")
	notActive := failed(CheckNodeNotActive, "node-1", "")
	running := failed(CheckUpdateRunning, "", stackService)
	notWhatRuns := failed(CheckSpecNotRunning, "", stackService)

	for _, tc := range []struct {
		name, base string
		change     func(*install)
		want       Check
	}{
		{"all in order", "swarm-stack.json", nil, passed},
		{"no leader", "swarm-stack.json", quorumGone, failed(CheckNoQuorum, "", "")},
		{"the node is down", "swarm-stack.json", ownNode("down", ""), notReady},
		{"the node's state is unknown", "swarm-stack.json", ownNode("unknown", ""), notReady},
		{"the node is disconnected", "swarm-stack.json", ownNode("disconnected", ""), notReady},
		{"the node is paused", "swarm-stack.json", ownNode("", "pause"), notActive},
		{"the node is drained", "swarm-stack.json", ownNode("", "drain"), notActive},
		{"an update runs", "swarm-stack.json", updating("updating"), running},
		{"a rollback runs", "swarm-stack.json", updating("rollback_started"), running},
		{"an update of a service made by hand runs", "swarm-service.json", updating("updating"),
			failed(CheckUpdateRunning, "", handService)},
		// An update that has stopped, however it ended, is in nobody's way.
		{"a paused update", "swarm-stack.json", updating("paused"), passed},
		{"a completed update", "swarm-stack.json", updating("completed"), passed},
		{"a paused rollback", "swarm-stack.json", updating("rollback_paused"), passed},
		{"a completed rollback", "swarm-stack.json", updating("rollback_completed"), passed},

		{"no leader before all else", "swarm-stack.json", changed(updating("updating"), ownNode("down", "drain"), quorumGone),
			failed(CheckNoQuorum, "", "")},
		{"not ready before not active", "swarm-stack.json", changed(updating("updating"), ownNode("down", "drain")), notReady},
		{"not active before an update", "swarm-stack.json", changed(updating("updating"), ownNode("", "drain")), notActive},

		// The way back starts what the service names, so that has to be what runs.
		{"the service names what the server's task does not run", "swarm-stack.json", movedOn, notWhatRuns},
		{"the same after a paused update", "swarm-stack.json", changed(movedOn, updating("paused")), notWhatRuns},
		{"the same of a service made by hand", "swarm-service.json", movedOn, failed(CheckSpecNotRunning, "", handService)},
		{"an update before the spec", "swarm-stack.json", changed(movedOn, updating("updating")), running},
		// Swarm keeps a task through a change of the placement alone that its node still satisfies.
		{"a change of the placement alone", "swarm-stack.json", func(in *install) {
			in.engine.ServiceRows[0].Constraints = []string{"node.role == manager"}
		}, passed},

		{"the engine info cannot be read", "swarm-stack.json", func(in *install) { in.engine.FailInfo = true }, notChecked},
		{"the node list cannot be read", "swarm-stack.json", failing("/nodes"), notChecked},
		{"the node is not in the list", "swarm-stack.json",
			func(in *install) { in.engine.NodeRows = in.engine.NodeRows[1:] }, notChecked},
		{"the service cannot be read", "swarm-stack.json", failing("/services/"), notChecked},
		{"the tasks cannot be read", "swarm-stack.json", failing("/tasks"), notChecked},
		{"the server's task is not listed", "swarm-stack.json", func(in *install) { in.engine.Tasks = nil }, notChecked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := goodInstall(t, tc.base)
			withPulled(in)
			if tc.change != nil {
				tc.change(in)
			}
			got, _, logs := allGood().preflight(t, in)
			if c := swarmCheckOf(t, got); !reflect.DeepEqual(c, tc.want) {
				t.Errorf("swarm check = %+v, want %+v", c, tc.want)
			}
			if tc.want.State != Passed && got.Ready() {
				t.Error("Ready() = true")
			}
			// What could not be read is in the log, for the page that sends an admin there.
			warned := strings.Contains(logs.String(), `"check":"swarm"`)
			if want := tc.want.State == NotChecked; warned != want {
				t.Errorf("a warning of the swarm check: %t, want %t: %s", warned, want, logs)
			}
		})
	}
}

// heldRead makes the engine hold the reads of exactly path until the test ends, and returns what is closed when the
// first one arrives. It holds nothing before armed says so.
func heldRead(t *testing.T, path string, armed func() bool) (hook func(string) string, arrived chan struct{}, release func()) {
	t.Helper()
	arrived = make(chan struct{}, 1)
	held := make(chan struct{})
	return func(p string) string {
		if p != path || !armed() {
			return ""
		}
		select {
		case arrived <- struct{}{}:
		default:
		}
		<-held
		return "given up"
	}, arrived, func() { close(held) }
}

// Without a leader a list of the services takes 20 seconds to fail. The check does not need it: /info says that the
// leader is gone. A read that does not come back ends with the time the answer has.
func TestSwarmCheckIsBounded(t *testing.T) {
	want := Check{ID: SwarmCheck, State: Failed, Reason: CheckNoQuorum}

	t.Run("no leader is told by the info read alone", func(t *testing.T) {
		in := capableStack(t)
		quorumGone(in)
		hook, _, release := heldRead(t, "/services", func() bool { return true })
		in.engine.FailRead = hook
		fake := engineWith(t, in.doc, in.engine)
		t.Cleanup(release)
		s := allGood().service(in, fake, slog.New(slog.DiscardHandler))
		ctx := testsupport.Context(t)

		if c := swarmCheckOf(t, s.Preflight(ctx)); !reflect.DeepEqual(c, want) {
			t.Errorf("swarm check = %+v, want %+v", c, want)
		}

		known := s.identify(ctx)
		cli, err := dockerx.New(engine.LocalSocketTransport{Path: fake.SocketPath()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cli.Close() })
		before := len(fake.RequestLines())
		if c := s.checkSwarm(ctx, cli, known, false); !reflect.DeepEqual(c, want) {
			t.Errorf("swarm check = %+v, want %+v", c, want)
		}
		if got := fake.RequestLines()[before:]; !slices.Equal(got, []string{"HEAD /_ping", "GET /info"}) {
			t.Errorf("the check asked %q, want the info alone", got)
		}
	})

	t.Run("a read that does not come back", func(t *testing.T) {
		in := capableStack(t)
		armed := make(chan struct{})
		id := in.doc.Config.Labels[labelSwarmServiceID]
		hook, arrived, release := heldRead(t, "/services/"+id, func() bool {
			select {
			case <-armed:
				return true
			default:
				return false
			}
		})
		in.engine.FailRead = hook
		fake := engineWith(t, in.doc, in.engine)
		t.Cleanup(release)
		s := New(Options{SocketPath: fake.SocketPath(), SelfID: in.selfID, DataDir: configuredDataDir,
			Log: slog.New(slog.DiscardHandler), Timeout: time.Minute})
		known := s.identify(testsupport.Context(t))
		cli, err := dockerx.New(engine.LocalSocketTransport{Path: fake.SocketPath()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cli.Close() })
		close(armed)

		ctx, cancel := context.WithCancel(testsupport.Context(t))
		defer cancel()
		answer := make(chan Check, 1)
		go func() { answer <- s.checkSwarm(ctx, cli, known, false) }()
		testsupport.Await(t, "the read of the service", arrived)
		cancel()

		got := testsupport.Await(t, "the check to end with its context", answer)
		if unread := (Check{ID: SwarmCheck, State: NotChecked, Reason: CheckEngineNoAnswer}); !reflect.DeepEqual(got, unread) {
			t.Errorf("swarm check = %+v, want %+v", got, unread)
		}
	})
}
