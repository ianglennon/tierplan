// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The driver of the proxies and of keepalived, on a real database and gate, with a port that says what a test sets.

var (
	digestA = "sha256:" + strings.Repeat("a", 64)
	digestB = "sha256:" + strings.Repeat("b", 64)
	digestC = "sha256:" + strings.Repeat("c", 64)
	digestD = "sha256:" + strings.Repeat("d", 64)
)

const (
	proxyOld = "proxy:0.5.0"
	proxyNew = "proxy:0.5.1"

	keepalivedOld = "keepalived:0.5.0"
	keepalivedNew = "keepalived:0.5.1"
)

// The limits of a swarm's proxy on two nodes.
const twoNodes = ProxySwarm + 2*ProxyPerNode

// rollBackCall is one call of RollBackStandalone.
type rollBackCall struct{ envID, nodeID, previous string }

// stagePort is the ingress deployer as a test sets it.
type stagePort struct {
	alone    bool
	facts    map[Kind]ServiceFacts
	factsErr error
	// errs fails the reads of one kind.
	errs map[Kind]error
	loop LoopState
	// deploying and deployed are what the port answers of the deploy of a standalone host's proxy.
	deploying bool
	deployed  time.Time
	// onFacts, when set, is called once by the next read of facts, after which the port has the facts it answers.
	onFacts func()
	// since is what LoopState was asked about last.
	since  time.Time
	vip    VIPState
	vipErr error
	// vipSince is every time that VIPVerdict was asked about.
	vipSince          []time.Time
	reference, digest string
	answer            Rollback
	answerErr         error
	onRollBack        func()
	rollBacks         []rollBackCall
	wakes             int
}

func (p *stagePort) Facts(_ context.Context, _ string, kind Kind) (ServiceFacts, error) {
	facts, err := p.facts[kind], cmp.Or(p.errs[kind], p.factsErr)
	if then := p.onFacts; then != nil {
		p.onFacts = nil
		then()
	}
	return facts, err
}

func (p *stagePort) Wake(string) { p.wakes++ }

func (p *stagePort) Standalone(context.Context, string) (bool, error) { return p.alone, nil }

func (p *stagePort) LoopState(_ context.Context, _ string, _ Kind, since time.Time) (LoopState, error) {
	p.since = since
	return p.loop, nil
}

func (p *stagePort) Deploying(string) (bool, time.Time) { return p.deploying, p.deployed }

func (p *stagePort) VIPVerdict(_ context.Context, _ string, since time.Time) (VIPState, error) {
	p.vipSince = append(p.vipSince, since)
	return p.vip, p.vipErr
}

func (p *stagePort) StandaloneImage(context.Context, string, string) (string, string, error) {
	return p.reference, p.digest, p.factsErr
}

func (p *stagePort) RollBackStandalone(_ context.Context, envID, nodeID, previous string) (Rollback, error) {
	p.rollBacks = append(p.rollBacks, rollBackCall{envID, nodeID, previous})
	if p.onRollBack != nil {
		p.onRollBack()
	}
	return p.answer, p.answerErr
}

// stageRig is a coordinator with the drivers it makes of the port.
type stageRig struct {
	*machineRig
	port *stagePort
}

// newStageRig plans a running run over the rows of env, whose proxies are to get proxyNew.
func newStageRig(t *testing.T, env site) *stageRig {
	t.Helper()
	r := &stageRig{machineRig: newMachineRig(t), port: &stagePort{facts: map[Kind]ServiceFacts{}, answer: RolledBackDone}}
	r.options.drivers, r.options.Ingress = nil, r.port
	r.restart()
	rows := fleet(env)
	for i := range rows {
		rows[i].ToImage = proxyNew
		if rows[i].Kind == KindKeepalived {
			rows[i].ToImage = keepalivedNew
		}
	}
	r.plan(t, aRun(RunRunning), rows...)
	return r
}

// claim takes the one write of the part under way, as the loop does before it writes a service at version.
func (r *stageRig) claim(t *testing.T, kind Kind, version uint64) {
	t.Helper()
	h := NewHolds(r.db, "v0.5.1", slog.New(slog.DiscardHandler)).WithClock(r.clock)
	v, err := h.Held(testsupport.Context(t), "a", kind, "")
	if err != nil {
		t.Fatal(err)
	}
	ok, err := h.Claim(testsupport.Context(t), v, version)
	if err != nil || !ok {
		t.Fatalf("Claim = %v, %v", ok, err)
	}
}

// task is a task of a node on image; one that is wanted runs when its word says so.
func task(node, image string, state TaskState, wanted bool) TaskFact {
	return TaskFact{NodeID: node, Image: image, State: state, WantedRunning: wanted, Running: wanted && state == TaskRunning}
}

func runs(node, image string) TaskFact { return task(node, image, TaskRunning, true) }

// up is a node that is connected and ready on version.
func up(node, version string) NodeFact {
	return NodeFact{ID: "proxy-" + node, SwarmNodeID: node, Name: node, Connected: true, Ready: true, Version: version}
}

// swarmAt is a swarm's service with a task on image on each of two nodes, which are up on version.
func swarmAt(image string, index uint64, update UpdateState, version string) ServiceFacts {
	return ServiceFacts{
		ID: "svc", Name: "tierplan-ingress", Version: index, Image: image, Update: update,
		Tasks: []TaskFact{runs("n1", image), runs("n2", image)},
		Nodes: []NodeFact{up("n1", version), up("n2", version)},
	}
}

// before and after are the service as it was at version index 10, and as the loop's write left it.
func before() ServiceFacts { return swarmAt(proxyOld, 10, UpdateNone, "v0.5.0") }
func after() ServiceFacts  { return swarmAt(proxyNew, 11, UpdateCompleted, "v0.5.1") }

// with is f as change makes it.
func with(f ServiceFacts, change func(*ServiceFacts)) ServiceFacts {
	change(&f)
	return f
}

var swarmProxy = site{id: "a", name: "a", proxies: []string{"n1", "n2"}}

// opened is a swarm's proxy part that was opened and whose write the loop claimed, and when.
func opened(t *testing.T) (*stageRig, time.Time) {
	t.Helper()
	r := newStageRig(t, swarmProxy)
	r.port.facts[KindProxy] = before()
	r.step(t)
	r.want(t, "opened", KindProxy, "updating", "updating")
	if r.port.wakes != 1 {
		t.Fatalf("wakes = %d, want 1", r.port.wakes)
	}
	r.claim(t, KindProxy, 10)
	return r, r.clock.Now()
}

// TestStageProxyVerifies: a swarm's proxy is done only when the update has completed, every task runs the wanted image and
// every node that was connected before is back on the new version and ready (D-18).
func TestStageProxyVerifies(t *testing.T) {
	n2 := func(change func(*NodeFact)) ServiceFacts {
		return with(after(), func(f *ServiceFacts) { change(&f.Nodes[1]) })
	}
	for name, c := range map[string]struct {
		facts ServiceFacts
		want  []string
	}{
		"written and no state yet": {with(after(), func(f *ServiceFacts) { f.Update = UpdateNone }), []string{"updating", "updating"}},
		"the state of an earlier update": {with(after(), func(f *ServiceFacts) {
			f.Tasks = []TaskFact{runs("n1", proxyOld), runs("n2", proxyOld)}
		}), []string{"updating", "updating"}},
		"updating":                    {with(after(), func(f *ServiceFacts) { f.Update = UpdateUpdating }), []string{"updating", "updating"}},
		"completed with one old task": {with(after(), func(f *ServiceFacts) { f.Tasks[1] = runs("n2", proxyOld) }), []string{"updating", "updating"}},
		"a node not connected": {n2(func(n *NodeFact) { n.Connected, n.Ready = false, false }),
			[]string{"done", "verifying waiting_reconnect"}},
		"a node on the old version": {n2(func(n *NodeFact) { n.Version = "v0.5.0" }), []string{"done", "verifying waiting_reconnect"}},
		"a node not ready":          {n2(func(n *NodeFact) { n.Ready = false }), []string{"done", "verifying"}},
		"all good":                  {after(), []string{"done", "done"}},
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := opened(t)
			r.port.facts[KindProxy] = c.facts
			r.passes(t, 3)
			r.want(t, name, KindProxy, c.want...)
			if done := c.want[1] == "done"; (r.run(t).State == RunDone) != done {
				t.Errorf("the run is %s", r.run(t).State)
			}
		})
	}

	t.Run("a node that was not connected before does not hold it up", func(t *testing.T) {
		r := newStageRig(t, swarmProxy)
		gone := func(f *ServiceFacts) { f.Nodes[1].Connected, f.Nodes[1].Ready = false, false }
		r.port.facts[KindProxy] = with(before(), gone)
		r.step(t)
		r.claim(t, KindProxy, 10)
		r.port.facts[KindProxy] = with(after(), gone)
		r.passes(t, 2)
		r.want(t, "rolled out", KindProxy, "done", "done")
	})

	// A node that the swarm has down, drained or paused is not waited for, and is told as offline once the rest is through;
	// one that is no longer there as removed.
	for name, c := range map[string]struct {
		change func(*ServiceFacts)
		want   string
	}{
		"a paused or drained node": {func(f *ServiceFacts) {
			f.Tasks = f.Tasks[:1]
			f.Nodes[1] = NodeFact{ID: "proxy-n2", SwarmNodeID: "n2", Away: true}
		}, "skipped offline"},
		"a node that left the swarm": {func(f *ServiceFacts) { f.Tasks, f.Nodes = f.Tasks[:1], f.Nodes[:1] }, "skipped removed"},
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := opened(t)
			r.port.facts[KindProxy] = with(after(), c.change)
			r.passes(t, 3)
			r.want(t, name, KindProxy, "done", c.want)
		})
	}

	t.Run("completed is waited for only of a write", func(t *testing.T) {
		// A service the loop created has no update state: the claim of a creation records no index.
		r := newStageRig(t, swarmProxy)
		r.port.facts[KindProxy] = ServiceFacts{Update: UpdateNone, Nodes: before().Nodes}
		r.step(t)
		r.claim(t, KindProxy, 0)
		r.port.facts[KindProxy] = with(after(), func(f *ServiceFacts) { f.Update = UpdateNone })
		r.passes(t, 2)
		r.want(t, "created", KindProxy, "done", "done")
	})
}

// TestStageProxyFails: what swarm took back gives its reason from the tasks, a paused roll is not finished, and past the
// limit of 15 minutes plus 2 per node a roll that does not end has failed.
func TestStageProxyFails(t *testing.T) {
	// rolledBack is the service as swarm left it after it took the write back, with the task of the new image in word.
	rolledBack := func(word TaskState) ServiceFacts {
		return with(before(), func(f *ServiceFacts) {
			f.Version, f.Update = 13, UpdateRolledBack
			if word != "" {
				f.Tasks = append(f.Tasks, task("n1", proxyNew, word, false))
			}
		})
	}
	for name, c := range map[string]struct {
		word TaskState
		want string
	}{
		"the image was not there":       {TaskPullFailed, "failed image_unavailable done"},
		"the new one ended at once":     {TaskExited, "failed not_started done"},
		"it was never healthy":          {TaskNeverHealthy, "failed not_ready done"},
		"no task says why":              {"", "failed not_finished done"},
		"it was still starting when up": {TaskStarting, "failed timeout done"},
	} {
		t.Run("swarm took it back: "+name, func(t *testing.T) {
			r, _ := opened(t)
			r.port.facts[KindProxy] = rolledBack(c.word)
			r.passes(t, 2)
			r.want(t, name, KindProxy, c.want, c.want)
			if r.run(t).State != RunHalted || len(r.port.rollBacks) != 0 {
				t.Errorf("run %s, roll backs %v: a swarm's proxy is rolled back by swarm", r.run(t).State, r.port.rollBacks)
			}
		})
	}

	t.Run("rolling back is waited for to its end", func(t *testing.T) {
		r, written := opened(t)
		r.port.facts[KindProxy] = with(rolledBack(TaskExited), func(f *ServiceFacts) { f.Update = UpdateRollingBack })
		r.step(t)
		r.want(t, "rolling back", KindProxy, "updating rolling_back", "updating rolling_back")
		r.at(t, written, twoNodes-time.Second)
		r.want(t, "just before the limit", KindProxy, "updating rolling_back", "updating rolling_back")
		r.port.facts[KindProxy] = rolledBack(TaskExited)
		r.step(t)
		r.want(t, "rolled back", KindProxy, "failed not_started done", "failed not_started done")
	})

	// A node that is down, or an old image that is gone, leaves swarm rolling back for ever. No action is possible while
	// the run goes on, so it has to stop by itself.
	t.Run("a way back of swarm that does not end", func(t *testing.T) {
		stuck := with(rolledBack(TaskExited), func(f *ServiceFacts) { f.Update = UpdateRollingBack })
		r, written := opened(t)
		r.port.facts[KindProxy] = stuck
		r.at(t, written, twoNodes)
		r.want(t, "at the limit", KindProxy, "failed not_started rolling_back", "failed not_started rolling_back")
		failed := r.clock.Now()
		r.at(t, failed, twoNodes-time.Second)
		r.want(t, "just before the limit of the way back", KindProxy, "failed not_started rolling_back", "failed not_started rolling_back")
		r.at(t, failed, twoNodes)
		r.passes(t, 1)
		r.want(t, "at the limit of the way back", KindProxy, "failed not_started not_done", "failed not_started not_done")
		if got := r.run(t).State; got != RunHalted {
			t.Errorf("the run is %s, want it halted for a person", got)
		}
	})
	t.Run("a way back of swarm is done once no proxy of the new version runs", func(t *testing.T) {
		r, _ := opened(t)
		stays := with(rolledBack(TaskExited), func(f *ServiceFacts) { f.Tasks = append(f.Tasks, runs("n2", proxyNew)) })
		r.port.facts[KindProxy] = stays
		r.passes(t, 2)
		r.want(t, "one still runs", KindProxy, "failed not_started rolling_back", "failed not_started rolling_back")
		failed := r.clock.Now()
		r.at(t, failed, twoNodes-time.Second)
		r.want(t, "just before the limit", KindProxy, "failed not_started rolling_back", "failed not_started rolling_back")
		r.port.facts[KindProxy] = rolledBack(TaskExited)
		r.step(t)
		r.want(t, "none runs", KindProxy, "failed not_started done", "failed not_started done")
	})
	t.Run("a proxy of the new version that stays", func(t *testing.T) {
		r, _ := opened(t)
		r.port.facts[KindProxy] = with(rolledBack(TaskExited), func(f *ServiceFacts) { f.Tasks = append(f.Tasks, runs("n2", proxyNew)) })
		r.step(t)
		r.at(t, r.clock.Now(), twoNodes)
		r.want(t, "at the limit", KindProxy, "failed not_started not_done", "failed not_started not_done")
	})
	t.Run("a way back of swarm that ends after the part failed", func(t *testing.T) {
		r, written := opened(t)
		r.port.facts[KindProxy] = with(rolledBack(TaskExited), func(f *ServiceFacts) { f.Update = UpdateRollingBack })
		r.at(t, written, twoNodes)
		r.clock.advance(time.Minute)
		r.port.facts[KindProxy] = rolledBack(TaskExited)
		r.passes(t, 2)
		r.want(t, "rolled back", KindProxy, "failed not_started done", "failed not_started done")
	})

	t.Run("paused", func(t *testing.T) {
		r, _ := opened(t)
		r.port.facts[KindProxy] = with(after(), func(f *ServiceFacts) { f.Update = UpdatePaused })
		r.step(t)
		r.want(t, "paused", KindProxy, "failed not_finished not_done", "failed not_finished not_done")
	})

	for name, c := range map[string]struct {
		facts  ServiceFacts
		before []string
		want   []string
	}{
		"swarm does not end": {
			with(after(), func(f *ServiceFacts) { f.Update, f.Tasks[1] = UpdateUpdating, runs("n2", proxyOld) }),
			[]string{"updating", "updating"}, []string{"failed timeout not_done", "failed timeout not_done"},
		},
		"a node never connects": {
			with(after(), func(f *ServiceFacts) { f.Nodes[1].Connected, f.Nodes[1].Ready = false, false }),
			[]string{"done", "verifying waiting_reconnect"}, []string{"done", "failed not_connected not_done"},
		},
		"a node comes back on another version": {
			with(after(), func(f *ServiceFacts) { f.Nodes[1].Version = "v0.5.0" }),
			[]string{"done", "verifying waiting_reconnect"}, []string{"done", "failed wrong_version not_done"},
		},
		"a node never gets ready": {
			with(after(), func(f *ServiceFacts) { f.Nodes[1].Ready = false }),
			[]string{"done", "verifying"}, []string{"done", "failed not_ready not_done"},
		},
	} {
		t.Run("past the limit: "+name, func(t *testing.T) {
			r, written := opened(t)
			r.port.facts[KindProxy] = c.facts
			r.passes(t, 2)
			r.at(t, written, twoNodes-time.Second)
			r.want(t, "just before the limit", KindProxy, c.before...)
			r.at(t, written, twoNodes)
			r.want(t, "at the limit", KindProxy, c.want...)
			for _, row := range r.rows(t) {
				if row.FromImage != proxyOld || row.FromVersion != "v0.5.0" {
					t.Errorf("the row of %s has %q of %q on record", row.NodeID, row.FromImage, row.FromVersion)
				}
			}
		})
	}

	// What the loop ran into, when it has not written the service.
	for name, c := range map[string]struct {
		loop  LoopState
		after time.Duration
		want  string
	}{
		// The engine has just answered, so the word is of an earlier pass of the loop, which then goes on trying.
		"unreachable":    {LoopUnreachable, twoNodes, "failed timeout unchanged"},
		"not allowed":    {LoopNotAllowed, NotWrittenFor, "manual not_allowed"},
		"write failed":   {LoopWriteFailed, NotWrittenFor, "failed write_failed unchanged"},
		"locked":         {LoopBusy, BusyFor, "skipped busy"},
		"nothing to say": {LoopQuiet, twoNodes, "failed timeout unchanged"},
	} {
		t.Run("not written: "+name, func(t *testing.T) {
			r := newStageRig(t, swarmProxy)
			r.port.facts[KindProxy], r.port.loop = before(), c.loop
			r.step(t)
			begun := r.clock.Now()
			r.at(t, begun, c.after-time.Second)
			r.want(t, "just before", KindProxy, "updating", "updating")
			if !r.port.since.Equal(begun) {
				t.Errorf("the loop was asked about since %v, want since the part was opened", r.port.since)
			}
			r.at(t, begun, c.after)
			r.step(t)
			r.want(t, "at the limit", KindProxy, c.want, c.want)
		})
	}

	// The loop claims and writes between the coordinator's read of the row and its commit: what was decided is of a part
	// that was not written, so it is not recorded, and the next pass looks at what the write did.
	for name, c := range map[string]struct {
		loop  LoopState
		err   error
		after time.Duration
	}{
		"unreachable":  {LoopUnreachable, ErrUnreachable, NotWrittenFor},
		"not allowed":  {LoopNotAllowed, nil, NotWrittenFor},
		"write failed": {LoopWriteFailed, nil, NotWrittenFor},
		"locked":       {LoopBusy, nil, BusyFor},
		"time ran out": {LoopQuiet, nil, twoNodes},
	} {
		t.Run("written while it was judged: "+name, func(t *testing.T) {
			r := newStageRig(t, swarmProxy)
			r.port.facts[KindProxy] = before()
			r.step(t)
			begun := r.clock.Now()
			r.port.loop, r.port.factsErr = c.loop, c.err
			r.port.onFacts = func() {
				r.claim(t, KindProxy, 10)
				r.port.loop, r.port.factsErr = LoopQuiet, nil
				r.port.facts[KindProxy] = with(after(), func(f *ServiceFacts) { f.Update = UpdatePaused })
			}
			r.at(t, begun, c.after)
			r.want(t, "at the limit", KindProxy, "updating", "updating")
			r.passes(t, 2)
			r.want(t, "the write is judged", KindProxy, "failed not_finished not_done", "failed not_finished not_done")
			if got := r.run(t).State; got != RunHalted {
				t.Errorf("the run is %s, want it halted", got)
			}
		})
	}

	t.Run("switched off meanwhile", func(t *testing.T) {
		r, _ := opened(t)
		r.port.loop = LoopOff
		r.step(t)
		r.want(t, "switched off", KindProxy, "skipped removed", "skipped removed")
	})

	for name, c := range map[string]struct {
		err  error
		want string
	}{
		"unreachable": {ErrUnreachable, "skipped unreachable"},
		"refused":     {ErrNotAllowed, "manual not_allowed"},
	} {
		t.Run("cannot be read before it is opened: "+name, func(t *testing.T) {
			r := newStageRig(t, swarmProxy)
			r.port.factsErr = c.err
			r.step(t)
			begun := r.clock.Now()
			r.at(t, begun, NotWrittenFor-time.Second)
			r.want(t, "just before", KindProxy, "queued", "queued")
			r.at(t, begun, NotWrittenFor)
			r.want(t, "at the limit", KindProxy, c.want, c.want)
		})
		t.Run("cannot be read once opened, nothing written: "+name, func(t *testing.T) {
			r := newStageRig(t, swarmProxy)
			r.port.facts[KindProxy] = before()
			r.step(t)
			begun := r.clock.Now()
			r.port.factsErr = c.err
			r.clock.advance(NotWrittenFor - time.Second)
			if err := r.c.Step(testsupport.Context(t)); err == nil {
				t.Error("a read that failed was not told")
			}
			r.want(t, "just before", KindProxy, "updating", "updating")
			r.at(t, begun, NotWrittenFor)
			r.want(t, "at the limit", KindProxy, c.want, c.want)
		})
	}

	t.Run("cannot be read after the write", func(t *testing.T) {
		r, written := opened(t)
		r.port.factsErr = ErrUnreachable
		r.clock.advance(twoNodes - time.Second)
		_ = r.c.Step(testsupport.Context(t))
		r.want(t, "just before", KindProxy, "updating", "updating")
		r.at(t, written, twoNodes)
		r.want(t, "at the limit", KindProxy, "failed timeout rolling_back", "failed timeout rolling_back")
		// What swarm did cannot be seen: after PutBackRetryFor it is unknown.
		failed := r.clock.Now()
		r.at(t, failed, PutBackRetryFor-time.Second)
		r.want(t, "just before the answer", KindProxy, "failed timeout rolling_back", "failed timeout rolling_back")
		r.at(t, failed, PutBackRetryFor)
		r.want(t, "unknown", KindProxy, "failed timeout unknown", "failed timeout unknown")
	})

	// After a restart of the server nothing has reconnected yet: a limit that ran out meanwhile is not applied at once, and
	// runs again from the start of the process.
	t.Run("settling after a start", func(t *testing.T) {
		r, _ := opened(t)
		r.port.facts[KindProxy] = with(after(), func(f *ServiceFacts) { f.Nodes[1].Connected, f.Nodes[1].Ready = false, false })
		r.passes(t, 2)
		r.clock.advance(time.Hour)
		r.restart()
		started := r.clock.Now()
		r.step(t)
		for _, d := range []time.Duration{SettleAfterStart, twoNodes - time.Second} {
			r.at(t, started, d)
			r.want(t, fmt.Sprintf("%v after the start", d), KindProxy, "done", "verifying waiting_reconnect")
		}
		r.at(t, started, twoNodes)
		r.want(t, "a limit after the start", KindProxy, "done", "failed not_connected not_done")
	})
}

// TestFailedReason: every row of the table "From what the tasks show to a reason" in the contract, for each kind, and two
// words at once.
func TestFailedReason(t *testing.T) {
	for _, kind := range []Kind{KindProxy, KindKeepalived, KindAgent} {
		unhealthy := ReasonNotReady
		if kind == KindAgent {
			unhealthy = ReasonNotConnected // healthy means connected (D-41)
		}
		for name, c := range map[string]struct {
			words            []TaskState
			gaveUp, wrongOne bool
			want             Reason
		}{
			"pull_failed":            {words: []TaskState{TaskPullFailed}, want: ReasonImageUnavailable},
			"exited":                 {words: []TaskState{TaskExited}, want: ReasonNotStarted},
			"never_healthy":          {words: []TaskState{TaskNeverHealthy}, want: unhealthy},
			"starting":               {words: []TaskState{TaskStarting}, want: ReasonTimeout},
			"running, paused":        {words: []TaskState{TaskRunning, TaskRunning}, gaveUp: true, want: ReasonNotFinished},
			"running, not back":      {words: []TaskState{TaskRunning, TaskRunning}, want: ReasonNotConnected},
			"running, other version": {words: []TaskState{TaskRunning}, wrongOne: true, want: ReasonWrongVersion},
			"no task, gave up":       {gaveUp: true, want: ReasonNotFinished},
			"pull before exit":       {words: []TaskState{TaskExited, TaskPullFailed}, want: ReasonImageUnavailable},
			"exit before health":     {words: []TaskState{TaskNeverHealthy, TaskExited}, want: ReasonNotStarted},
			"health before starting": {words: []TaskState{TaskStarting, TaskNeverHealthy}, want: unhealthy},
			"starting before paused": {words: []TaskState{TaskRunning, TaskStarting}, gaveUp: true, want: ReasonTimeout},
		} {
			t.Run(string(kind)+" "+name, func(t *testing.T) {
				var tasks []TaskFact
				for i, w := range c.words {
					tasks = append(tasks, task(fmt.Sprint("n", i), proxyNew, w, true))
				}
				if got := failedReason(kind, tasks, c.gaveUp, c.wrongOne); got != c.want {
					t.Errorf("failedReason = %q, want %q", got, c.want)
				}
			})
		}
	}
}

// hostRef is the reference that names exactly the image a standalone host had.
var hostRef = proxyOld + "@" + digestA

// hostAt is the proxy container of a standalone host, which runs and whose node is up on version.
func hostAt(image, version string) ServiceFacts {
	return ServiceFacts{
		ID: "c1", Name: "tierplan-ingress-proxy-1", Image: image, Update: UpdateNone,
		Tasks: []TaskFact{runs("host", image)}, Nodes: []NodeFact{up("host", version)},
	}
}

// openedHost is a standalone host's proxy part that was opened.
func openedHost(t *testing.T) *stageRig {
	t.Helper()
	r := newStageRig(t, site{id: "a", name: "a", proxies: []string{"host"}})
	r.port.alone, r.port.reference, r.port.digest = true, hostRef, digestA
	r.port.facts[KindProxy] = hostAt(proxyOld, "v0.5.0")
	r.step(t)
	r.want(t, "opened", KindProxy, "updating")
	return r
}

// TestStageStandalone: a standalone host's proxy that does not come back within 5 minutes is failed, that is stored, and
// then its project is brought up on the image it had (D-18).
func TestStageStandalone(t *testing.T) {
	// broken is the host after the write, its node not back.
	broken := with(hostAt(proxyNew, "v0.5.1"), func(f *ServiceFacts) { f.Nodes[0].Connected, f.Nodes[0].Ready = false, false })

	t.Run("good", func(t *testing.T) {
		r := openedHost(t)
		r.claim(t, KindProxy, 0)
		r.port.facts[KindProxy] = hostAt(proxyNew, "v0.5.1")
		r.passes(t, 2)
		r.want(t, "back", KindProxy, "done")
		if len(r.port.rollBacks) != 0 || r.run(t).State != RunDone {
			t.Errorf("roll backs %v, run %s", r.port.rollBacks, r.run(t).State)
		}
	})

	for _, answer := range []Rollback{RolledBackDone, RolledBackUnchanged, RolledBackNotDone, RolledBackUnknown} {
		t.Run("failed after 5 minutes, "+string(answer), func(t *testing.T) {
			r := openedHost(t)
			r.claim(t, KindProxy, 0)
			written := r.clock.Now()
			r.port.facts[KindProxy], r.port.answer = broken, answer
			var during []string
			r.port.onRollBack = func() { during = r.said(t, KindProxy) }
			r.passes(t, 2)
			r.at(t, written, ProxyStandalone-time.Second)
			r.want(t, "just before", KindProxy, "verifying waiting_reconnect")
			r.at(t, written, ProxyStandalone)
			r.passes(t, 1)
			r.want(t, "at 5 minutes", KindProxy, "failed not_connected "+string(answer))
			if want := []rollBackCall{{"a", "host", hostRef}}; !slices.Equal(r.port.rollBacks, want) {
				t.Errorf("roll backs = %v, want %v", r.port.rollBacks, want)
			}
			if !slices.Equal(during, []string{"failed not_connected rolling_back"}) {
				t.Errorf("when the way back was asked the row was %q: the failure is stored first", during)
			}
		})
	}

	for name, c := range map[string]struct {
		word TaskState
		want string
	}{
		"the container ends":      {TaskExited, "failed not_started done"},
		"the container is unwell": {TaskNeverHealthy, "failed not_ready done"},
		"it is still not healthy": {TaskStarting, "failed timeout done"},
	} {
		t.Run(name, func(t *testing.T) {
			r := openedHost(t)
			r.claim(t, KindProxy, 0)
			written := r.clock.Now()
			r.port.facts[KindProxy] = with(broken, func(f *ServiceFacts) { f.Tasks = []TaskFact{task("host", proxyNew, c.word, true)} })
			r.at(t, written, ProxyStandalone-time.Second)
			r.want(t, "just before", KindProxy, "updating")
			r.at(t, written, ProxyStandalone)
			r.want(t, "at 5 minutes", KindProxy, c.want)
		})
	}

	// The deploy that took the claim pulls the image first, which a slow line needs longer for than the limit.
	t.Run("the limit runs from the end of the deploy", func(t *testing.T) {
		r := openedHost(t)
		r.claim(t, KindProxy, 0)
		written := r.clock.Now()
		r.port.deploying = true
		r.at(t, written, ProxyPull-time.Second)
		r.want(t, "while it is brought up", KindProxy, "updating")
		ended := r.clock.Now()
		r.port.deploying, r.port.deployed, r.port.facts[KindProxy] = false, ended, broken
		r.passes(t, 2)
		r.at(t, ended, ProxyStandalone-time.Second)
		r.want(t, "just before the limit", KindProxy, "verifying waiting_reconnect")
		r.at(t, ended, ProxyStandalone)
		r.want(t, "at the limit", KindProxy, "failed not_connected done")
	})
	t.Run("a host that is not read while it is brought up", func(t *testing.T) {
		r := openedHost(t)
		r.claim(t, KindProxy, 0)
		r.port.deploying, r.port.factsErr = true, ErrUnreachable
		r.clock.advance(ProxyPull - time.Second)
		if err := r.c.Step(testsupport.Context(t)); !errors.Is(err, ErrUnreachable) {
			t.Fatalf("Step: %v, want it to say that the host was not read", err)
		}
		r.want(t, "while it is brought up", KindProxy, "updating")
		ended := r.clock.Now()
		r.port.deploying, r.port.deployed = false, ended
		r.at(t, ended, ProxyStandalone)
		if got := r.row(t, "a-proxy-host"); got.State != StateFailed || got.Reason != ReasonTimeout {
			t.Errorf("at the limit the row is %s %s, want it failed", got.State, got.Reason)
		}
	})
	t.Run("a deploy that does not end", func(t *testing.T) {
		r := openedHost(t)
		r.claim(t, KindProxy, 0)
		written := r.clock.Now()
		r.port.deploying = true
		r.at(t, written, ProxyPull+ProxyStandalone-time.Second)
		r.want(t, "just before", KindProxy, "updating")
		r.at(t, written, ProxyPull+ProxyStandalone)
		if got := r.row(t, "a-proxy-host"); got.State != StateFailed || got.Reason != ReasonTimeout {
			t.Errorf("after the longest pull and the limit the row is %s %s, want it failed", got.State, got.Reason)
		}
	})
	t.Run("a deploy of before the claim", func(t *testing.T) {
		r := openedHost(t)
		r.port.deployed = r.clock.Now()
		r.clock.advance(time.Minute)
		r.claim(t, KindProxy, 0)
		written := r.clock.Now()
		r.at(t, written, ProxyStandalone-time.Second)
		r.want(t, "just before", KindProxy, "updating")
		r.at(t, written, ProxyStandalone)
		if got := r.row(t, "a-proxy-host"); got.State != StateFailed {
			t.Errorf("at the limit the row is %s, want it failed", got.State)
		}
	})

	t.Run("the deploy failed", func(t *testing.T) {
		r := openedHost(t)
		r.claim(t, KindProxy, 0)
		r.port.loop = LoopWriteFailed
		r.step(t)
		r.want(t, "at once, since the loop does not try again", KindProxy, "failed write_failed done")
	})

	t.Run("a read-only host", func(t *testing.T) {
		r := openedHost(t)
		r.claim(t, KindProxy, 0)
		r.port.loop = LoopNotAllowed
		r.step(t)
		r.want(t, "read-only", KindProxy, "manual not_allowed")
		if len(r.port.rollBacks) != 0 {
			t.Errorf("roll backs = %v", r.port.rollBacks)
		}
	})

	t.Run("never written", func(t *testing.T) {
		r := openedHost(t)
		begun := r.clock.Now()
		r.port.answer = RolledBackUnchanged
		r.at(t, begun, ProxyStandalone-time.Second)
		r.want(t, "just before", KindProxy, "updating")
		r.at(t, begun, ProxyStandalone)
		r.want(t, "at 5 minutes", KindProxy, "failed timeout unchanged")
	})

	t.Run("nothing on record and nothing written", func(t *testing.T) {
		r := newStageRig(t, site{id: "a", name: "a", proxies: []string{"host"}})
		r.port.alone, r.port.loop = true, LoopWriteFailed
		r.port.facts[KindProxy] = ServiceFacts{Update: UpdateNone, Nodes: []NodeFact{up("host", "v0.5.0")}}
		r.step(t)
		r.at(t, r.clock.Now(), NotWrittenFor)
		r.want(t, "failed", KindProxy, "failed write_failed unchanged")
		if len(r.port.rollBacks) != 0 {
			t.Errorf("roll backs = %v", r.port.rollBacks)
		}
	})

	// Bringing a project up on the recorded image is the same whether it is done once or twice (54-08).
	t.Run("asked again after a restart", func(t *testing.T) {
		port := &stagePort{alone: true, answer: RolledBackDone}
		d := ingressStage{ingress: port, clock: &handClock{now: begin}, reach: &reach{at: begin}}
		p := part{
			Key:  PartKey{RunID: "run", EnvID: "a", Kind: KindProxy},
			Rows: []Row{{Kind: KindProxy, NodeID: "host", State: StateFailed, FromImage: hostRef, ToImage: proxyNew, SentAt: begin}},
		}
		for _, again := range []bool{false, true} {
			if got, err := d.PutBack(testsupport.Context(t), p, again); err != nil || got != RolledBackDone {
				t.Fatalf("PutBack = %q, %v", got, err)
			}
		}
		if len(port.rollBacks) != 2 {
			t.Errorf("roll backs = %v, want two", port.rollBacks)
		}
	})
}

// TestStageRecordsImages: what a part had and got is recorded, per node where they differ (D-28), and what it had is
// recorded before it is opened and then kept.
func TestStageRecordsImages(t *testing.T) {
	olderA, olderB := proxyOld+"@"+digestA, "proxy:0.4.9@"+digestB
	differ := with(before(), func(f *ServiceFacts) {
		f.Tasks = []TaskFact{runs("n1", olderA), runs("n2", olderB)}
		f.Nodes[1].Version = "v0.4.9"
	})
	newer := with(after(), func(f *ServiceFacts) {
		f.Tasks = []TaskFact{runs("n1", proxyNew+"@"+digestC), runs("n2", proxyNew+"@"+digestD)}
	})
	type had struct{ image, digest, version, to, toDigest, service string }
	on := func(t *testing.T, r *stageRig, want ...had) {
		t.Helper()
		var got []had
		for _, row := range r.rows(t) {
			got = append(got, had{row.FromImage, row.FromDigest, row.FromVersion, row.ToImage, row.ToDigest, row.ServiceName})
		}
		if !slices.Equal(got, want) {
			t.Fatalf("on record =\n %+v\nwant\n %+v", got, want)
		}
	}
	was := []had{
		{olderA, digestA, "v0.5.0", proxyNew, "", "tierplan-ingress"},
		{olderB, digestB, "v0.4.9", proxyNew, "", "tierplan-ingress"},
	}

	t.Run("a swarm, before and after", func(t *testing.T) {
		r := newStageRig(t, swarmProxy)
		r.port.facts[KindProxy] = differ
		r.step(t)
		on(t, r, was...)
		for _, row := range r.rows(t) {
			if !row.ConnectedBefore {
				t.Errorf("the node %s is not on record as connected before", row.NodeID)
			}
		}
		r.claim(t, KindProxy, 10)
		r.port.facts[KindProxy] = newer
		r.passes(t, 2)
		got := slices.Clone(was)
		got[0].toDigest, got[1].toDigest = digestC, digestD
		on(t, r, got...)
	})

	t.Run("Try again keeps what the part had", func(t *testing.T) {
		r := newStageRig(t, swarmProxy)
		r.port.facts[KindProxy] = differ
		r.step(t)
		r.claim(t, KindProxy, 10)
		r.port.facts[KindProxy] = with(newer, func(f *ServiceFacts) { f.Update = UpdatePaused })
		r.step(t)
		r.passes(t, 1)
		if got := r.run(t).State; got != RunHalted {
			t.Fatalf("the run is %s", got)
		}
		ctx := testsupport.Context(t)
		err := r.s.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := r.s.RequeuePart(ctx, tx, PartKey{RunID: "run", EnvID: "a", Kind: KindProxy}); err != nil {
				return err
			}
			_, err := r.s.MoveRun(ctx, tx, "run", RunHalted, RunMove{To: RunRunning, At: r.clock.Now()})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		r.port.facts[KindProxy] = newer
		r.step(t)
		for i, row := range r.rows(t) {
			if row.FromImage != was[i].image || row.FromVersion != was[i].version {
				t.Errorf("after Try again node %s had %q of %q", row.NodeID, row.FromImage, row.FromVersion)
			}
		}
	})

	t.Run("a standalone host", func(t *testing.T) {
		r := newStageRig(t, site{id: "a", name: "a", proxies: []string{"host"}})
		// A bare tag, as the container's label holds it, cannot be gone back to: a plan's value of it is written over.
		if _, err := r.db.Write.Exec(`UPDATE rollout_components SET from_image = ?`, proxyOld); err != nil {
			t.Fatal(err)
		}
		r.port.alone, r.port.reference, r.port.digest = true, hostRef, digestA
		r.port.facts[KindProxy] = hostAt(proxyOld, "v0.5.0")
		r.step(t)
		on(t, r, had{hostRef, digestA, "v0.5.0", proxyNew, "", ""})
		r.claim(t, KindProxy, 0)
		r.port.reference, r.port.digest = proxyNew+"@"+digestC, digestC
		r.port.facts[KindProxy] = with(hostAt(proxyNew, "v0.5.1"), func(f *ServiceFacts) { f.Digest = digestC })
		r.passes(t, 2)
		on(t, r, had{hostRef, digestA, "v0.5.0", proxyNew, digestC, ""})
	})
}

// TestStageAlreadyThere: a part that already runs the wanted image is looked at like any other and done without a write
// (D-29).
func TestStageAlreadyThere(t *testing.T) {
	for _, update := range []UpdateState{UpdateNone, UpdateCompleted} {
		t.Run(string(update), func(t *testing.T) {
			r := newStageRig(t, swarmProxy)
			r.port.facts[KindProxy] = with(after(), func(f *ServiceFacts) { f.Update = update })
			r.step(t)
			r.want(t, "opened", KindProxy, "updating", "updating")
			r.step(t)
			r.want(t, "looked at", KindProxy, "verifying", "verifying")
			r.step(t)
			r.want(t, "verified", KindProxy, "done", "done")
			for _, row := range r.rows(t) {
				if !row.SentAt.IsZero() {
					t.Errorf("a write was claimed at %v", row.SentAt)
				}
			}
			if r.run(t).State != RunDone || len(r.port.rollBacks) != 0 {
				t.Errorf("run %s, roll backs %v", r.run(t).State, r.port.rollBacks)
			}
		})
	}
}

// held is keepalived's service as it was at version index 10, and updated as the loop's write left it, on two nodes.
func held() ServiceFacts    { return swarmAt(keepalivedOld, 10, UpdateNone, "v0.5.1") }
func updated() ServiceFacts { return swarmAt(keepalivedNew, 11, UpdateCompleted, "v0.5.1") }

var swarmVIP = site{id: "a", name: "a", vips: []string{"n1", "n2"}}

// The verdicts of a virtual IP on two nodes: one holder and a node that could take over, and the same settled with both
// heard.
var (
	standby = VIPState{Known: true, Holder: "n1", Standby: "n2", Possible: 2}
	settled = VIPState{Known: true, Holder: "n1", HolderSettled: true, Standby: "n2", Possible: 2, Heard: true}
)

// vipRigOf is a planned keepalived part whose verdict is v.
func vipRigOf(t *testing.T, v VIPState) *stageRig {
	t.Helper()
	r := newStageRig(t, swarmVIP)
	r.port.facts[KindKeepalived], r.port.vip = held(), v
	return r
}

// TestStageKeepalivedWaits: keepalived is not written before there is one holder and another node that could take over;
// after 5 minutes without that the part has failed as no_standby with nothing changed (D-19).
func TestStageKeepalivedWaits(t *testing.T) {
	waiting := []string{"queued waiting_standby", "queued waiting_standby"}
	for name, v := range map[string]VIPState{
		"no standby":         {Known: true, Holder: "n1", Possible: 2},
		"two holders":        {Known: true, Standby: "n2", Possible: 2},
		"no holder":          {Known: true, Possible: 2},
		"nothing known":      {Possible: 2},
		"nothing known, odd": {Holder: "n1", Standby: "n2", Possible: 2},
		"no node could":      {Known: true},
	} {
		t.Run("comes in time: "+name, func(t *testing.T) {
			r := vipRigOf(t, v)
			r.step(t)
			begun := r.clock.Now()
			r.at(t, begun, KeepalivedBefore-time.Second)
			r.want(t, "just before the limit", KindKeepalived, waiting...)
			if r.port.wakes != 0 {
				t.Fatalf("woken %d times while waiting", r.port.wakes)
			}
			r.port.vip = standby
			r.step(t)
			r.want(t, "a standby came", KindKeepalived, "updating", "updating")
			if r.port.wakes != 1 {
				t.Errorf("wakes = %d, want 1", r.port.wakes)
			}
		})
		t.Run("does not come: "+name, func(t *testing.T) {
			r := vipRigOf(t, v)
			r.step(t)
			r.at(t, r.clock.Now(), KeepalivedBefore)
			r.step(t)
			r.want(t, "at the limit", KindKeepalived, "failed no_standby unchanged", "failed no_standby unchanged")
			if r.run(t).State != RunHalted || r.port.wakes != 0 || len(r.port.rollBacks) != 0 {
				t.Errorf("run %s, wakes %d, roll backs %v", r.run(t).State, r.port.wakes, r.port.rollBacks)
			}
		})
	}

	t.Run("one possible node", func(t *testing.T) {
		r := vipRigOf(t, VIPState{Possible: 1})
		r.step(t)
		r.want(t, "at once", KindKeepalived, "updating", "updating")
	})

	t.Run("switched off meanwhile", func(t *testing.T) {
		r := vipRigOf(t, VIPState{})
		r.port.loop = LoopOff
		r.step(t)
		r.want(t, "switched off", KindKeepalived, "skipped removed", "skipped removed")
	})

	t.Run("the verdict cannot be read", func(t *testing.T) {
		r := vipRigOf(t, standby)
		r.port.vipErr = ErrUnreachable
		r.step(t)
		begun := r.clock.Now()
		r.at(t, begun, NotWrittenFor-time.Second)
		r.want(t, "just before", KindKeepalived, "queued", "queued")
		r.at(t, begun, NotWrittenFor)
		r.want(t, "at the limit", KindKeepalived, "skipped unreachable", "skipped unreachable")
	})

	// keepalived of proxies that were left goes on only when they answer on the version that it needs.
	for name, c := range map[string]struct {
		version string
		want    string
	}{
		"they answer on the new version": {"v0.5.1", "updating"},
		"they are on the old version":    {"v0.5.0", "skipped unreachable"},
	} {
		t.Run("its proxies were left and "+name, func(t *testing.T) {
			r := newStageRig(t, site{id: "a", name: "a", proxies: []string{"n1", "n2"}, vips: []string{"n1", "n2"}})
			r.port.facts[KindKeepalived], r.port.vip = swarmAt(keepalivedOld, 10, UpdateNone, c.version), standby
			r.port.errs = map[Kind]error{KindProxy: ErrUnreachable}
			r.step(t)
			r.at(t, r.clock.Now(), NotWrittenFor)
			r.step(t)
			r.want(t, "the proxies", KindProxy, "skipped unreachable", "skipped unreachable")
			r.want(t, "keepalived", KindKeepalived, c.want, c.want)
		})
	}
}

// openedVIP is a keepalived part that was opened and whose write the loop claimed, and when.
func openedVIP(t *testing.T) (*stageRig, time.Time) {
	t.Helper()
	r := vipRigOf(t, standby)
	r.step(t)
	r.want(t, "opened", KindKeepalived, "updating", "updating")
	r.claim(t, KindKeepalived, 10)
	r.port.facts[KindKeepalived] = updated()
	return r, r.clock.Now()
}

// TestStageKeepalivedVerifies: keepalived is done only with the update completed, one settled holder and every node
// heard since the write (D-19).
func TestStageKeepalivedVerifies(t *testing.T) {
	limit := KeepalivedAfter + 2*KeepalivedPerNode
	unsettled := map[string]VIPState{
		"a node not heard":       {Known: true, Holder: "n1", HolderSettled: true, Possible: 2},
		"the holder not settled": {Known: true, Holder: "n1", Heard: true, Possible: 2},
		"two holders":            {Known: true, Heard: true, Possible: 2},
		"nothing known":          {Possible: 2},
	}

	t.Run("done once settled", func(t *testing.T) {
		r, written := openedVIP(t)
		for _, v := range unsettled {
			r.port.vip = v
			r.passes(t, 2)
			r.want(t, "unsettled", KindKeepalived, "verifying", "verifying")
		}
		r.port.vip = settled
		r.step(t)
		r.want(t, "settled", KindKeepalived, "done", "done")
		if last := r.port.vipSince[len(r.port.vipSince)-1]; !last.Equal(written) {
			t.Errorf("the verdict was asked about since %v, want since the write at %v", last, written)
		}
		if r.run(t).State != RunDone {
			t.Errorf("the run is %s", r.run(t).State)
		}
	})

	t.Run("the update not completed", func(t *testing.T) {
		r, _ := openedVIP(t)
		r.port.vip = settled
		r.port.facts[KindKeepalived] = with(updated(), func(f *ServiceFacts) { f.Update = UpdateUpdating })
		r.passes(t, 3)
		r.want(t, "updating", KindKeepalived, "updating", "updating")
	})

	for name, v := range unsettled {
		t.Run("past the limit: "+name, func(t *testing.T) {
			r, written := openedVIP(t)
			r.port.vip = v
			r.passes(t, 2)
			r.at(t, written, limit-time.Second)
			r.want(t, "just before", KindKeepalived, "verifying", "verifying")
			r.at(t, written, limit)
			r.want(t, "at the limit", KindKeepalived, "failed holder_unsettled not_done", "failed holder_unsettled not_done")
		})
	}

	t.Run("past the limit: the verdict cannot be read", func(t *testing.T) {
		r, written := openedVIP(t)
		r.port.vipErr = ErrUnreachable
		r.clock.advance(limit - time.Second)
		if err := r.c.Step(testsupport.Context(t)); err == nil {
			t.Error("a read that failed was not told")
		}
		r.want(t, "just before", KindKeepalived, "updating", "updating")
		r.at(t, written, limit)
		r.want(t, "at the limit", KindKeepalived, "failed holder_unsettled not_done", "failed holder_unsettled not_done")
	})

	t.Run("a way back of swarm that does not end", func(t *testing.T) {
		r, written := openedVIP(t)
		r.port.facts[KindKeepalived] = with(held(), func(f *ServiceFacts) {
			f.Version, f.Update = 12, UpdateRollingBack
			f.Tasks = append(f.Tasks, task("n1", keepalivedNew, TaskExited, false))
		})
		r.at(t, written, limit)
		r.at(t, r.clock.Now(), limit)
		r.passes(t, 1)
		r.want(t, "in the end", KindKeepalived, "failed not_started not_done", "failed not_started not_done")
		if got := r.run(t).State; got != RunHalted {
			t.Errorf("the run is %s, want it halted for a person", got)
		}
	})

	t.Run("swarm took it back", func(t *testing.T) {
		r, _ := openedVIP(t)
		r.port.facts[KindKeepalived] = with(held(), func(f *ServiceFacts) {
			f.Version, f.Update = 13, UpdateRolledBack
			f.Tasks = append(f.Tasks, task("n1", keepalivedNew, TaskExited, false))
		})
		r.passes(t, 2)
		r.want(t, "taken back", KindKeepalived, "failed not_started done", "failed not_started done")
	})
}
