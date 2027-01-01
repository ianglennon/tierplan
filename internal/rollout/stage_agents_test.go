// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/proto/wire"
)

// The driver of the agents, on a real database and gate, with an updater that says what a test sets.

// The limit of a swarm's agents on two nodes.
const twoAgents = AgentSwarm + 2*AgentPerNode

var (
	twoNodeSwarm = site{id: "a", name: "a", agents: []string{"n1", "n2"}}
	oneHostOf    = site{id: "h", name: "h", agents: []string{"h1"}}
)

// wereOn are two agents on 0.5.0, and areOn the same two on 0.5.1.
func wereOn() []AgentFact { return []AgentFact{agentOn("n1", "0.5.0"), agentOn("n2", "0.5.0")} }
func areOn() []AgentFact  { return []AgentFact{agentOn("n1", "0.5.1"), agentOn("n2", "0.5.1")} }

// atStart is the swarm's service before anything was written, and rolled after the manager's agent wrote it.
func atStart() AgentFacts { return swarmOf(agentOld, 10, UpdateNone, wereOn()...) }
func rolled() AgentFacts  { return swarmOf(agentNew, 11, UpdateCompleted, areOn()...) }

// altered is f as change makes it.
func altered(f AgentFacts, change func(*AgentFacts)) AgentFacts {
	change(&f)
	return f
}

// openedSwarm is a swarm's agent part that was opened and whose one message was sent, and when.
func openedSwarm(t *testing.T) (*agentRig, time.Time) {
	t.Helper()
	r := newAgentRig(t, twoNodeSwarm)
	r.port.facts["a"] = atStart()
	r.step(t)
	r.want(t, "opened", KindAgent, "updating", "updating")
	if want := []string{"a/"}; !slices.Equal(r.sent, want) {
		t.Fatalf("sent %v, want %v", r.sent, want)
	}
	return r, r.clock.Now()
}

// openedAgentHost is the same of the agent of a standalone host.
func openedAgentHost(t *testing.T) (*agentRig, time.Time) {
	t.Helper()
	r := newAgentRig(t, oneHostOf)
	r.port.facts["h"] = hostsOf(agentOn("h1", "0.5.0"))
	r.step(t)
	r.want(t, "opened", KindAgent, "updating")
	if want := []string{"h/h1"}; !slices.Equal(r.sent, want) {
		t.Fatalf("sent %v, want %v", r.sent, want)
	}
	return r, r.clock.Now()
}

// TestStageAgentsVerifies: an agent part is done when every agent of it that was connected before is connected again on
// the target version, once the swarm is through with its roll (D-20).
func TestStageAgentsVerifies(t *testing.T) {
	t.Run("a swarm records what it had before anything is written", func(t *testing.T) {
		r, at := openedSwarm(t)
		for _, row := range r.rows(t) {
			if row.ServiceName != "tierplan-agent" || row.ServiceVersion != 10 || row.FromImage != agentOld+"@"+digestA ||
				row.FromDigest != digestA || row.FromVersion != "0.5.0" || !row.ConnectedBefore || row.Scanner != "" {
				t.Errorf("row %s = %+v", row.ID, row)
			}
			if !row.SentAt.Equal(at) {
				t.Errorf("row %s was claimed at %v, want %v", row.ID, row.SentAt, at)
			}
		}
	})

	for name, c := range map[string]struct {
		facts AgentFacts
		want  []string
	}{
		"written and no state yet": {altered(rolled(), func(f *AgentFacts) { f.Service.Update = UpdateNone }),
			[]string{"updating", "updating"}},
		"the state of an earlier update": {altered(rolled(), func(f *AgentFacts) {
			f.Service.Tasks = []TaskFact{runs("s-n1", agentOld), runs("s-n2", agentOld)}
		}), []string{"updating", "updating"}},
		"rolling, one back": {swarmOf(agentNew, 11, UpdateUpdating, agentOn("n1", "0.5.1"), offline("n2")),
			[]string{"updating", "updating waiting_reconnect"}},
		"through, one not connected": {swarmOf(agentNew, 11, UpdateCompleted, agentOn("n1", "0.5.1"), offline("n2")),
			[]string{"done", "verifying waiting_reconnect"}},
		"all back": {rolled(), []string{"done", "done"}},
		"an agent that is new since the start": {swarmOf(agentNew, 11, UpdateCompleted,
			append(areOn(), agentOn("n3", "0.5.0"))...), []string{"done", "done"}},
		"an agent that left": {swarmOf(agentNew, 11, UpdateCompleted, agentOn("n1", "0.5.1")),
			[]string{"done", "skipped removed"}},
		"a node the swarm has away": {altered(swarmOf(agentNew, 11, UpdateCompleted, agentOn("n1", "0.5.1"), offline("n2")),
			func(f *AgentFacts) { f.Service.Tasks, f.Service.Nodes[1].Away = f.Service.Tasks[:1], true }),
			[]string{"done", "skipped offline"}},
	} {
		t.Run("a swarm: "+name, func(t *testing.T) {
			r, _ := openedSwarm(t)
			r.port.facts["a"] = c.facts
			r.passes(t, 2)
			r.want(t, name, KindAgent, c.want...)
			if done := !slices.ContainsFunc(r.rows(t), isUnderWay); (r.run(t).State == RunDone) != done {
				t.Errorf("the run is %s", r.run(t).State)
			}
		})
	}

	t.Run("a swarm: what it got is on record", func(t *testing.T) {
		r, _ := openedSwarm(t)
		r.port.facts["a"] = rolled()
		r.passes(t, 2)
		for _, row := range r.rows(t) {
			if row.ToDigest != digestB || row.Scanner != ScannerDigest || row.FromImage != agentOld+"@"+digestA {
				t.Errorf("row %s = %+v", row.ID, row)
			}
		}
		if r.run(t).State != RunDone || len(r.port.putBacks) != 0 {
			t.Errorf("run %s, put backs %v", r.run(t).State, r.port.putBacks)
		}
	})

	t.Run("an agent that was offline before does not hold it up", func(t *testing.T) {
		r := newAgentRig(t, twoNodeSwarm)
		if _, err := r.db.Write.Exec(`UPDATE rollout_components SET connected_before = 0 WHERE node_id = 'n2'`); err != nil {
			t.Fatal(err)
		}
		r.clock.advance(SettleAfterStart)
		r.port.facts["a"] = swarmOf(agentOld, 10, UpdateNone, agentOn("n1", "0.5.0"), offline("n2"))
		r.step(t)
		r.want(t, "opened", KindAgent, "updating", "skipped offline")
		r.port.facts["a"] = swarmOf(agentNew, 11, UpdateCompleted, agentOn("n1", "0.5.1"), offline("n2"))
		r.passes(t, 2)
		r.want(t, "back", KindAgent, "done", "skipped offline")
		if r.run(t).State != RunDone {
			t.Errorf("the run is %s", r.run(t).State)
		}
	})

	t.Run("one that was connected before is waited for when the part is opened", func(t *testing.T) {
		r := newAgentRig(t, twoNodeSwarm)
		r.clock.advance(SettleAfterStart)
		r.port.facts["a"] = swarmOf(agentOld, 10, UpdateNone, agentOn("n1", "0.5.0"), offline("n2"))
		r.step(t)
		since := r.clock.Now()
		r.at(t, since, NotWrittenFor-time.Second)
		r.want(t, "waited for", KindAgent, "queued", "queued")
		if len(r.port.sweeps) != 0 {
			t.Errorf("sweeps %v before the part was opened", r.port.sweeps)
		}
		r.at(t, since, NotWrittenFor)
		r.want(t, "not come", KindAgent, "updating", "skipped offline")
	})

	t.Run("while the server has just started an offline agent is waited for", func(t *testing.T) {
		r := newAgentRig(t, twoNodeSwarm)
		if _, err := r.db.Write.Exec(`UPDATE rollout_components SET connected_before = 0`); err != nil {
			t.Fatal(err)
		}
		r.port.facts["a"] = swarmOf(agentOld, 10, UpdateNone, agentOn("n1", "0.5.0"), offline("n2"))
		r.passes(t, 2)
		r.want(t, "just started", KindAgent, "queued", "queued")
		r.port.facts["a"] = atStart()
		r.step(t)
		r.want(t, "connected", KindAgent, "updating", "updating")
	})

	t.Run("an agent that comes back on another version", func(t *testing.T) {
		r, sent := openedSwarm(t)
		r.port.facts["a"] = swarmOf(agentNew, 11, UpdateCompleted, agentOn("n1", "0.5.1"), agentOn("n2", "0.5.2"))
		r.passes(t, 2)
		r.want(t, "back on another", KindAgent, "done", "verifying")
		r.at(t, sent, twoAgents)
		r.passes(t, 2)
		// The swarm is through and every agent is healthy, so there is nothing to put back.
		r.want(t, "at the limit", KindAgent, "done", "failed wrong_version not_done")
		if r.run(t).State != RunHalted || len(r.port.putBacks) != 0 {
			t.Errorf("run %s, put backs %v", r.run(t).State, r.port.putBacks)
		}
	})

	t.Run("a removed environment", func(t *testing.T) {
		r := newAgentRig(t, twoNodeSwarm)
		r.port.errs["a"] = ErrRemoved
		r.step(t)
		r.want(t, "removed", KindAgent, "skipped removed", "skipped removed")
		if r.run(t).State != RunDone {
			t.Errorf("the run is %s", r.run(t).State)
		}
	})

	t.Run("a removed environment while under way", func(t *testing.T) {
		r, _ := openedSwarm(t)
		r.port.errs["a"] = ErrRemoved
		r.step(t)
		r.want(t, "removed", KindAgent, "skipped removed", "skipped removed")
	})

	// What is manual or skipped is sorted out when the part is opened (D-10), and is no failure.
	four := site{id: "a", name: "a", agents: []string{"n1", "n2", "n3", "n4"}}
	t.Run("sorted out at the opening", func(t *testing.T) {
		r := newAgentRig(t, four)
		r.port.outside = map[string]Reason{"0.3.0": ReasonVersionWindow, "0.0.9": ReasonTooOld}
		r.port.facts["a"] = swarmOf(agentOld, 10, UpdateNone, agentOn("n1", "0.5.0"), agentOn("n2", "0.3.0"),
			agentOn("n3", "0.0.9"), agentOn("n4", "0.5.0").with(func(a *AgentFact) { a.SelfUpdate = false }))
		r.step(t)
		r.want(t, "opened", KindAgent, "updating", "manual version_window", "manual too_old", "manual self_update_off")
		if want := []string{"a/"}; !slices.Equal(r.sent, want) {
			t.Errorf("sent %v, want %v", r.sent, want)
		}
	})

	t.Run("automatic updates off", func(t *testing.T) {
		r := newAgentRig(t, twoNodeSwarm)
		r.port.facts["a"] = altered(atStart(), func(f *AgentFacts) { f.AutoUpdateOff = true })
		r.step(t)
		r.want(t, "off", KindAgent, "skipped auto_off", "skipped auto_off")
		if r.run(t).State != RunDone || len(r.port.sweeps) != 0 {
			t.Errorf("run %s, sweeps %v", r.run(t).State, r.port.sweeps)
		}
	})

	t.Run("agents that have the version already are only verified", func(t *testing.T) {
		r := newAgentRig(t, twoNodeSwarm)
		r.port.facts["a"] = altered(rolled(), func(f *AgentFacts) { f.AutoUpdateOff = true })
		r.passes(t, 3)
		r.want(t, "current", KindAgent, "done", "done")
		if len(r.sent) != 0 || r.run(t).State != RunDone {
			t.Errorf("sent %v, run %s", r.sent, r.run(t).State)
		}
	})

	t.Run("a swarm without a connected manager is waited for and then skipped", func(t *testing.T) {
		r := newAgentRig(t, twoNodeSwarm)
		r.clock.advance(SettleAfterStart)
		r.port.facts["a"] = unmanaged(wereOn()...)
		r.step(t)
		since := r.clock.Now()
		r.at(t, since, NotWrittenFor-time.Second)
		r.want(t, "waited for", KindAgent, "queued", "queued")
		r.at(t, since, NotWrittenFor)
		r.want(t, "given up", KindAgent, "skipped unreachable", "skipped unreachable")
	})

	t.Run("a standalone host", func(t *testing.T) {
		r, _ := openedAgentHost(t)
		row := r.rows(t)[0]
		if row.FromImage != agentOld+"@"+digestA || row.FromDigest != digestA || row.ServiceName != "" || row.Scanner != "" {
			t.Errorf("recorded %+v", row)
		}
		r.step(t)
		r.want(t, "not replaced yet", KindAgent, "updating")
		r.port.facts["h"] = hostsOf(offline("h1"))
		r.step(t)
		r.want(t, "being replaced", KindAgent, "verifying waiting_reconnect")
		r.port.facts["h"] = hostsOf(agentOn("h1", "0.5.1"))
		r.step(t)
		r.want(t, "back", KindAgent, "done")
		if got := r.rows(t)[0]; got.ToDigest != digestB || got.Scanner != ScannerDigest {
			t.Errorf("got %+v", got)
		}
		if r.run(t).State != RunDone || len(r.port.putBacks) != 0 {
			t.Errorf("run %s, put backs %v", r.run(t).State, r.port.putBacks)
		}
	})
}

// TestStageAgentsScanner: each reported scanner pin equals the one this release ships; another one fails the part, and
// none is noted and fails nothing (D-21). Nothing is written of a scanner before the agent is back (D-47).
func TestStageAgentsScanner(t *testing.T) {
	reports := func(digest string) AgentFacts {
		f := rolled()
		f.Agents[1].ScannerDigest = digest
		return f
	}
	for name, c := range map[string]struct {
		digest string
		want   string
		run    RunState
	}{
		"the pinned one": {ScannerDigest, "done", RunDone},
		"another one":    {digestA, "failed scanner_differs not_done", RunHalted},
		"none reported":  {"", "done", RunDone},
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := openedSwarm(t)
			r.port.facts["a"] = reports(c.digest)
			r.passes(t, 3)
			r.want(t, name, KindAgent, "done", c.want)
			if got := r.rows(t)[1].Scanner; got != c.digest {
				t.Errorf("the row holds the scanner %q, want what the agent reported, %q", got, c.digest)
			}
			if r.run(t).State != c.run || len(r.port.putBacks) != 0 {
				t.Errorf("run %s, put backs %v", r.run(t).State, r.port.putBacks)
			}
		})
	}

	t.Run("judged once the swarm is through", func(t *testing.T) {
		r, _ := openedSwarm(t)
		r.port.facts["a"] = altered(reports(digestA), func(f *AgentFacts) { f.Service.Update = UpdateUpdating })
		r.passes(t, 2)
		r.want(t, "rolling", KindAgent, "updating", "updating")
		for _, row := range r.rows(t) {
			if row.State != StateUpdating {
				t.Errorf("row %s is %s", row.ID, row.State)
			}
		}
	})
}

// TestStageAgentsFails: every host ends on the new agent, or on the old one with a reason (D-20, D-40, D-41).
func TestStageAgentsFails(t *testing.T) {
	// takenBack is the service as swarm left it after it took the write back, with the task of the new image in word.
	takenBack := func(word TaskState) AgentFacts {
		f := swarmOf(agentOld, 13, UpdateRolledBack, wereOn()...)
		if word != "" {
			f.Service.Tasks = append(f.Service.Tasks, task("s-n1", agentNew, word, false))
		}
		return f
	}
	for name, c := range map[string]struct {
		word TaskState
		want string
	}{
		"the image was not there":   {TaskPullFailed, "failed image_unavailable done"},
		"the new one ended at once": {TaskExited, "failed not_started done"},
		"it never connected":        {TaskNeverHealthy, "failed not_connected done"},
		"it was still starting":     {TaskStarting, "failed timeout done"},
		"no task says why":          {"", "failed not_finished done"},
	} {
		t.Run("swarm took it back: "+name, func(t *testing.T) {
			r, _ := openedSwarm(t)
			r.port.facts["a"] = takenBack(c.word)
			r.passes(t, 2)
			r.want(t, name, KindAgent, c.want, c.want)
			if r.run(t).State != RunHalted || len(r.port.putBacks) != 0 {
				t.Errorf("run %s, put backs %v: swarm has rolled it back itself", r.run(t).State, r.port.putBacks)
			}
		})
	}

	t.Run("a way back of the swarm is waited for to its end", func(t *testing.T) {
		r, sent := openedSwarm(t)
		r.port.facts["a"] = swarmOf(agentOld, 12, UpdateRollingBack, wereOn()...)
		r.step(t)
		r.want(t, "rolling back", KindAgent, "updating rolling_back", "updating rolling_back")
		r.at(t, sent, twoAgents-time.Second)
		r.want(t, "just before the limit", KindAgent, "updating rolling_back", "updating rolling_back")
		r.port.facts["a"] = takenBack(TaskNeverHealthy)
		r.passes(t, 2)
		r.want(t, "done", KindAgent, "failed not_connected done", "failed not_connected done")
	})

	t.Run("a way back of the swarm that does not end", func(t *testing.T) {
		r, sent := openedSwarm(t)
		r.port.facts["a"] = altered(swarmOf(agentOld, 12, UpdateRollingBack, wereOn()...), func(f *AgentFacts) {
			f.Service.Tasks = append(f.Service.Tasks, task("s-n1", agentNew, TaskNeverHealthy, false))
		})
		r.at(t, sent, twoAgents)
		r.want(t, "at the limit", KindAgent, "failed not_connected rolling_back", "failed not_connected rolling_back")
		failed := r.clock.Now()
		r.at(t, failed, twoAgents-time.Second)
		r.want(t, "just before the limit of the way back", KindAgent, "failed not_connected rolling_back", "failed not_connected rolling_back")
		r.at(t, failed, twoAgents)
		r.passes(t, 1)
		r.want(t, "at the limit of the way back", KindAgent, "failed not_connected not_done", "failed not_connected not_done")
		if got := r.run(t).State; got != RunHalted || len(r.port.putBacks) != 0 {
			t.Errorf("the run is %s and the put backs are %v, want it halted for a person", got, r.port.putBacks)
		}
	})

	// paused is a roll that the swarm stopped at the first node: its new agent never connected.
	paused := func() AgentFacts {
		f := swarmOf(agentNew, 11, UpdatePaused, offline("n1"), agentOn("n2", "0.5.0"))
		f.Service.Tasks = []TaskFact{task("s-n1", agentNew, TaskNeverHealthy, true), runs("s-n2", agentOld)}
		return f
	}
	back := putBackCall{"a", "", agentOld + "@" + digestA, "0.5.0"}
	// pausedPart is a swarm's part that failed on a paused roll and whose way back was asked for, and when.
	pausedPart := func(t *testing.T) (*agentRig, time.Time) {
		t.Helper()
		r, _ := openedSwarm(t)
		r.port.facts["a"] = paused()
		r.step(t)
		r.want(t, "paused", KindAgent, "failed not_connected rolling_back", "failed not_connected rolling_back")
		if want := []putBackCall{back}; !slices.Equal(r.port.putBacks, want) {
			t.Fatalf("put backs %v, want %v", r.port.putBacks, want)
		}
		return r, r.clock.Now()
	}
	// once fails unless exactly that one message was asked for.
	once := func(t *testing.T, r *agentRig) {
		t.Helper()
		if want := []putBackCall{back}; !slices.Equal(r.port.putBacks, want) {
			t.Fatalf("put backs %v, want %v", r.port.putBacks, want)
		}
	}
	putBack := func() AgentFacts { return swarmOf(agentOld, 12, UpdateCompleted, wereOn()...) }

	t.Run("a paused roll is put back and is done when the old one runs", func(t *testing.T) {
		r, _ := pausedPart(t)
		r.passes(t, 3)
		r.port.facts["a"] = swarmOf(agentOld, 12, UpdateUpdating, agentOn("n1", "0.5.0"), agentOn("n2", "0.5.0"))
		r.step(t)
		r.want(t, "on its way", KindAgent, "failed not_connected rolling_back", "failed not_connected rolling_back")
		r.port.facts["a"] = swarmOf(agentOld, 12, UpdateCompleted, offline("n1"), agentOn("n2", "0.5.0"))
		r.step(t)
		r.want(t, "not all connected", KindAgent, "failed not_connected rolling_back", "failed not_connected rolling_back")
		r.port.facts["a"] = putBack()
		r.passes(t, 2)
		r.want(t, "back", KindAgent, "failed not_connected done", "failed not_connected done")
		if r.run(t).State != RunHalted {
			t.Errorf("the run is %s", r.run(t).State)
		}
		once(t, r)
	})

	t.Run("a way back is done once no agent of the new version runs", func(t *testing.T) {
		r, _ := openedSwarm(t)
		stays := altered(takenBack(TaskNeverHealthy), func(f *AgentFacts) { f.Service.Tasks = append(f.Service.Tasks, runs("s-n2", agentNew)) })
		r.port.facts["a"] = stays
		r.passes(t, 2)
		r.want(t, "one still runs", KindAgent, "failed not_connected rolling_back", "failed not_connected rolling_back")
		r.at(t, r.clock.Now(), twoAgents)
		r.want(t, "at the limit", KindAgent, "failed not_connected not_done", "failed not_connected not_done")
	})

	t.Run("a paused roll that stays is not done", func(t *testing.T) {
		r, asked := pausedPart(t)
		r.at(t, asked, twoAgents-time.Second)
		r.want(t, "before the limit", KindAgent, "failed not_connected rolling_back", "failed not_connected rolling_back")
		r.at(t, asked, twoAgents)
		r.want(t, "at the limit", KindAgent, "failed not_connected not_done", "failed not_connected not_done")
		once(t, r)
	})

	t.Run("a half done roll is put back", func(t *testing.T) {
		r, sent := openedSwarm(t)
		r.port.facts["a"] = swarmOf(agentNew, 11, UpdateUpdating, agentOn("n1", "0.5.1"), agentOn("n2", "0.5.0"))
		r.at(t, sent, twoAgents)
		r.want(t, "at the limit", KindAgent, "failed timeout rolling_back", "failed timeout rolling_back")
		once(t, r)
	})

	t.Run("without a connected manager nothing is sent and it is not done", func(t *testing.T) {
		r, sent := openedSwarm(t)
		r.port.facts["a"] = unmanaged(offline("n1"), offline("n2"))
		r.at(t, sent, twoAgents-time.Second)
		r.want(t, "before the limit", KindAgent, "updating waiting_reconnect", "updating waiting_reconnect")
		r.clock.advance(time.Second)
		r.try(t)
		failed := r.clock.Now()
		r.want(t, "failed", KindAgent, "failed not_connected rolling_back", "failed not_connected rolling_back")
		for _, row := range r.rows(t) {
			if row.FromImage != agentOld+"@"+digestA || row.ServiceName != "tierplan-agent" || !row.RollbackSentAt.IsZero() {
				t.Errorf("row %s: %+v, want the command's image and name and no claim", row.ID, row)
			}
		}
		r.clock.advance(failed.Add(PutBackRetryFor - time.Second).Sub(r.clock.Now()))
		r.try(t)
		r.want(t, "still trying", KindAgent, "failed not_connected rolling_back", "failed not_connected rolling_back")
		r.clock.advance(time.Second)
		r.try(t)
		r.want(t, "given up", KindAgent, "failed not_connected not_done", "failed not_connected not_done")
		if len(r.port.putBacks) != 0 {
			t.Errorf("put backs %v, want none", r.port.putBacks)
		}
	})

	t.Run("a manager that connects in time gets one message", func(t *testing.T) {
		r, sent := openedSwarm(t)
		r.port.facts["a"] = unmanaged(offline("n1"), offline("n2"))
		r.clock.advance(sent.Add(twoAgents).Sub(r.clock.Now()))
		r.try(t)
		r.clock.advance(2 * time.Minute)
		r.try(t)
		r.port.facts["a"] = paused()
		r.passes(t, 3)
		once(t, r)
	})

	t.Run("a host that forbids self-update is not done at once", func(t *testing.T) {
		r, _ := openedSwarm(t)
		r.port.putBackErr = errors.Join(ErrNotSent, ErrRefused)
		r.port.facts["a"] = paused()
		r.passes(t, 2)
		r.want(t, "refused", KindAgent, "failed not_connected not_done", "failed not_connected not_done")
		once(t, r)
	})

	for name, c := range map[string]struct {
		facts AgentFacts
		want  string
		after time.Duration
	}{
		"and it was done":       {putBack(), "failed not_connected done", 0},
		"and nothing has moved": {paused(), "failed not_connected not_done", twoAgents},
	} {
		t.Run("asked again after a restart "+name, func(t *testing.T) {
			r, asked := pausedPart(t)
			r.restart()
			r.passes(t, 2)
			r.want(t, "after the restart", KindAgent, "failed not_connected rolling_back", "failed not_connected rolling_back")
			r.port.facts["a"] = c.facts
			if c.after > 0 {
				r.at(t, asked, c.after)
			}
			r.step(t)
			r.want(t, name, KindAgent, c.want, c.want)
			once(t, r)
		})
	}

	// The agent's refusal is told at once: nothing was changed.
	for code, reason := range map[string]string{
		wire.UpdateErrFailed: "write_failed", wire.UpdateErrBusy: "write_failed", wire.UpdateErrNotAManager: "write_failed",
		wire.UpdateErrImageInvalid: "image_unavailable", wire.UpdateErrImageNotOwnRepository: "image_unavailable",
	} {
		t.Run("the agent refused with "+code, func(t *testing.T) {
			r, _ := openedSwarm(t)
			r.port.facts["a"] = swarmOf(agentOld, 10, UpdateNone, failedWith(agentOn("n1", "0.5.0"), code),
				failedWith(agentOn("n2", "0.5.0"), code))
			r.passes(t, 2)
			want := "failed " + reason + " unchanged"
			r.want(t, code, KindAgent, want, want)
			if len(r.port.putBacks) != 0 {
				t.Errorf("put backs %v", r.port.putBacks)
			}
		})
	}

	t.Run("an answer that is missing fails nothing by itself", func(t *testing.T) {
		r, _ := openedSwarm(t)
		r.port.facts["a"] = swarmOf(agentNew, 11, UpdateUpdating, failedWith(agentOn("n1", "0.5.0"), AgentNoAnswer),
			failedWith(agentOn("n2", "0.5.0"), AgentNoAnswer))
		r.passes(t, 2)
		r.want(t, "rolling", KindAgent, "updating", "updating")
		r.port.facts["a"] = rolled()
		r.step(t)
		r.want(t, "through", KindAgent, "done", "done")
	})

	t.Run("a standalone host's helper took it back", func(t *testing.T) {
		r, _ := openedAgentHost(t)
		r.port.facts["h"] = hostsOf(failedWith(agentOn("h1", "0.5.0"), AgentRolledBack))
		r.passes(t, 2)
		r.want(t, "taken back", KindAgent, "failed not_connected done")
		if r.run(t).State != RunHalted || len(r.port.putBacks) != 0 {
			t.Errorf("run %s, put backs %v", r.run(t).State, r.port.putBacks)
		}
	})

	t.Run("a standalone host's agent refused", func(t *testing.T) {
		r, _ := openedAgentHost(t)
		r.port.facts["h"] = hostsOf(failedWith(agentOn("h1", "0.5.0"), wire.UpdateErrFailed))
		r.passes(t, 2)
		r.want(t, "refused", KindAgent, "failed write_failed unchanged")
	})

	for name, c := range map[string]struct {
		then AgentFacts
		want string
	}{
		"comes back on the old one": {hostsOf(agentOn("h1", "0.5.0")), "failed not_connected done"},
		"does not come back":        {hostsOf(offline("h1")), "failed not_connected not_done"},
	} {
		t.Run("a standalone host that is away at the limit and "+name, func(t *testing.T) {
			r, sent := openedAgentHost(t)
			r.port.facts["h"] = hostsOf(offline("h1"))
			r.at(t, sent, AgentStandalone)
			failed := r.clock.Now()
			r.want(t, "failed", KindAgent, "failed not_connected rolling_back")
			r.port.facts["h"] = c.then
			r.at(t, failed, AgentStandaloneBack)
			r.want(t, name, KindAgent, c.want)
			if len(r.port.putBacks) != 0 {
				t.Errorf("put backs %v: a host's own helper takes its agent back", r.port.putBacks)
			}
		})
	}

	t.Run("a standalone host that pulls slowly", func(t *testing.T) {
		r, sent := openedAgentHost(t)
		// The updater gives up on it after 150 seconds, which says nothing: the agent is still pulling.
		r.port.facts["h"] = hostsOf(failedWith(agentOn("h1", "0.5.0"), AgentNoNewVersion))
		r.at(t, sent, 10*time.Minute)
		r.want(t, "at the end of the longest pull", KindAgent, "updating")
		r.port.facts["h"] = hostsOf(agentOn("h1", "0.5.1"))
		r.passes(t, 2)
		r.want(t, "back on the new one", KindAgent, "done")
	})

	// The three time limits, each just before, at and just after (D-22).
	for name, c := range map[string]struct {
		site   site
		facts  AgentFacts
		limit  time.Duration
		reason string
	}{
		"a standalone host": {oneHostOf, hostsOf(agentOn("h1", "0.5.0")), AgentStandalone, "failed timeout"},
		"a swarm of one node": {site{id: "a", name: "a", agents: []string{"n1"}},
			swarmOf(agentOld, 10, UpdateNone, agentOn("n1", "0.5.0")), AgentSwarm + AgentPerNode, "failed timeout"},
		"a swarm of three nodes": {site{id: "a", name: "a", agents: []string{"n1", "n2", "n3"}},
			swarmOf(agentOld, 10, UpdateNone, append(wereOn(), agentOn("n3", "0.5.0"))...), AgentSwarm + 3*AgentPerNode,
			"failed timeout"},
	} {
		for when, after := range map[string]time.Duration{"just before": -time.Nanosecond, "at": 0, "just after": time.Second} {
			t.Run("the limit of "+name+", "+when, func(t *testing.T) {
				r := newAgentRig(t, c.site)
				r.port.facts[c.site.id] = c.facts
				r.step(t)
				r.at(t, r.clock.Now(), c.limit+after)
				got := r.row(t, c.site.id+"-agent-"+c.site.agents[0])
				if late := after >= 0; late != (got.State == StateFailed) || (late && got.Reason != ReasonTimeout) {
					t.Errorf("%v after the send the row is %s %s", c.limit+after, got.State, got.Reason)
				}
			})
		}
	}

	// What could not be sent is named for what stands in its way, and asked for again until then.
	for name, c := range map[string]struct {
		facts AgentFacts
		want  string
	}{
		"a manager that forbids self-update": {swarmOf(agentOld, 10, UpdateNone,
			agentOn("n1", "0.5.0").with(func(a *AgentFact) { a.SelfUpdate = false }), agentOn("n2", "0.5.0")),
			"manual self_update_off"},
		"no connected manager":       {unmanaged(wereOn()...), "skipped unreachable"},
		"nothing that says why":      {atStart(), "failed write_failed unchanged"},
		"automatic updates went off": {altered(atStart(), func(f *AgentFacts) { f.AutoUpdateOff = true }), "skipped auto_off"},
	} {
		t.Run("nothing was sent: "+name, func(t *testing.T) {
			r := newAgentRig(t, twoNodeSwarm)
			r.mute = true
			r.port.facts["a"] = atStart()
			r.step(t)
			opened := r.clock.Now()
			r.port.facts["a"] = c.facts
			r.at(t, opened, NotWrittenFor-time.Second)
			if c.want != "skipped auto_off" {
				r.want(t, "asked again", KindAgent, "updating", "updating")
				if len(r.port.sweeps) < 2 {
					t.Errorf("sweeps %v, want the updater asked again", r.port.sweeps)
				}
			}
			r.at(t, opened, NotWrittenFor)
			r.passes(t, 2)
			if got := r.said(t, KindAgent); got[1] != c.want {
				t.Errorf("the rows are %q, want %q", got, c.want)
			}
		})
	}

	// The updater claims and sends between the coordinator's read of the rows and its commit.
	t.Run("sent while it was judged", func(t *testing.T) {
		r := newAgentRig(t, twoNodeSwarm)
		r.mute = true
		r.port.facts["a"] = atStart()
		r.step(t)
		r.mute = false
		r.port.onFacts = func() {
			r.updaterSends(t, "a")
			r.port.facts["a"] = swarmOf(agentNew, 11, UpdatePaused, wereOn()...)
		}
		r.port.facts["a"] = altered(atStart(), func(f *AgentFacts) { f.AutoUpdateOff = true })
		r.step(t)
		r.want(t, "automatic updates went off", KindAgent, "updating", "updating")
		if len(r.sent) != 1 {
			t.Fatalf("sent %v, want one message", r.sent)
		}
		r.passes(t, 1)
		if got := r.row(t, "a-agent-n1"); got.State != StateFailed || got.Reason != ReasonNotFinished {
			t.Errorf("the row is %s %s, want the paused roll told", got.State, got.Reason)
		}
	})

	t.Run("an update that is still running is waited for", func(t *testing.T) {
		r := newAgentRig(t, twoNodeSwarm)
		r.mute = true
		r.port.facts["a"] = atStart()
		r.step(t)
		opened := r.clock.Now()
		r.port.facts["a"] = altered(atStart(), func(f *AgentFacts) { f.Agents[0].Update = AgentUpdating })
		r.at(t, opened, NotWrittenFor)
		r.want(t, "waited for", KindAgent, "updating", "updating")
		r.at(t, opened, twoAgents)
		r.want(t, "at the limit", KindAgent, "failed timeout unchanged", "failed timeout unchanged")
	})
}

// TestStageAgentsPace: the hosts of one environment follow one another, and nothing is opened after a failure (D-12,
// D-13).
func TestStageAgentsPace(t *testing.T) {
	both := func(one, two AgentFact) AgentFacts { return hostsOf(one, two) }
	twoHosts := site{id: "h", name: "h", agents: []string{"h1", "h2"}}
	first := func(t *testing.T) *agentRig {
		t.Helper()
		r := newAgentRig(t, twoHosts)
		r.port.facts["h"] = both(agentOn("h1", "0.5.0"), agentOn("h2", "0.5.0"))
		r.passes(t, 3)
		r.want(t, "the first host", KindAgent, "updating", "queued")
		if want := []string{"h/h1"}; !slices.Equal(r.sent, want) {
			t.Fatalf("sent %v, want %v", r.sent, want)
		}
		return r
	}

	t.Run("the second when the first is done", func(t *testing.T) {
		r := first(t)
		r.port.facts["h"] = both(agentOn("h1", "0.5.1"), agentOn("h2", "0.5.0"))
		r.passes(t, 3)
		r.want(t, "the second host", KindAgent, "done", "updating")
		if want := []string{"h/h1", "h/h2"}; !slices.Equal(r.sent, want) {
			t.Errorf("sent %v, want %v", r.sent, want)
		}
	})

	t.Run("the second is not opened after the first failed", func(t *testing.T) {
		r := first(t)
		r.port.facts["h"] = both(failedWith(agentOn("h1", "0.5.0"), wire.UpdateErrFailed), agentOn("h2", "0.5.0"))
		r.passes(t, 4)
		r.want(t, "halted", KindAgent, "failed write_failed unchanged", "queued")
		if want := []string{"h/h1"}; !slices.Equal(r.sent, want) || r.run(t).State != RunHalted {
			t.Errorf("sent %v, run %s", r.sent, r.run(t).State)
		}
	})
}
