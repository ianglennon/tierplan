// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"testing"
	"time"

	"github.com/ianglennon/tierplan/proto/testsupport"
)

// A part of a swarm that succeeded on one node and failed on another is tried again: the row that is done keeps the claim
// of the first attempt, and the new attempt is judged by its own.

// tryAgain is an admin's Try again of the part of a failed row, an hour after the run halted.
func (r *machineRig) tryAgain(t *testing.T, rowID string) {
	t.Helper()
	r.passes(t, 1)
	if got := r.run(t).State; got != RunHalted {
		t.Fatalf("the run is %s with %+v, want it halted", got, r.rows(t))
	}
	r.clock.advance(time.Hour)
	if err := r.s.WithAudit(r.options.Audit).WithClock(r.clock).Retry(testsupport.Context(t), "run", rowID, bob); err != nil {
		t.Fatal(err)
	}
}

func TestTryAgainIsJudgedByItsOwnClaim(t *testing.T) {
	// The part is on the wanted image already, so the new attempt writes nothing and has its limit from when it was opened.
	t.Run("a swarm's proxies, nothing to write", func(t *testing.T) {
		away := with(after(), func(f *ServiceFacts) { f.Nodes[1].Connected, f.Nodes[1].Ready = false, false })
		r, written := opened(t)
		r.port.facts[KindProxy] = away
		r.passes(t, 2)
		r.at(t, written, twoNodes)
		r.want(t, "the first attempt", KindProxy, "done", "failed not_connected not_done")

		r.tryAgain(t, "a-proxy-n2")
		r.step(t)
		opened := r.clock.Now()
		r.want(t, "opened again", KindProxy, "done", "updating")
		r.passes(t, 2)
		r.want(t, "a moment later", KindProxy, "done", "verifying waiting_reconnect")
		r.at(t, opened, twoNodes-time.Second)
		r.want(t, "just before its own limit", KindProxy, "done", "verifying waiting_reconnect")
		r.at(t, opened, twoNodes)
		r.want(t, "at its own limit", KindProxy, "done", "failed not_connected not_done")

		r.tryAgain(t, "a-proxy-n2")
		r.step(t)
		r.port.facts[KindProxy] = after()
		r.passes(t, 2)
		r.want(t, "the node is back", KindProxy, "done", "done")
		if got := r.run(t).State; got != RunDone {
			t.Errorf("the run is %s", got)
		}
	})

	// Swarm stopped halfway, and by hand the service got its old image back: the new attempt writes at another index.
	t.Run("a swarm's proxies, written again", func(t *testing.T) {
		r, written := opened(t)
		r.port.facts[KindProxy] = with(after(), func(f *ServiceFacts) { f.Nodes[1].Connected, f.Nodes[1].Ready = false, false })
		r.passes(t, 2)
		r.at(t, written, twoNodes)
		r.port.facts[KindProxy] = swarmAt(proxyOld, 20, UpdateCompleted, "v0.5.0")
		r.tryAgain(t, "a-proxy-n2")
		r.step(t)
		// The index moved on since the first claim, which says nothing about the attempt that has not written yet.
		r.passes(t, 2)
		r.want(t, "not written yet", KindProxy, "done", "updating")
		r.claim(t, KindProxy, 20)
		again := r.clock.Now()
		r.port.facts[KindProxy] = swarmAt(proxyNew, 21, UpdateUpdating, "v0.5.0")
		r.at(t, again, twoNodes-time.Second)
		r.want(t, "rolling", KindProxy, "done", "updating")
		r.port.facts[KindProxy] = swarmAt(proxyNew, 21, UpdateCompleted, "v0.5.1")
		r.passes(t, 2)
		r.want(t, "through", KindProxy, "done", "done")
	})

	t.Run("keepalived", func(t *testing.T) {
		limit := KeepalivedAfter + 2*KeepalivedPerNode
		r, written := openedVIP(t)
		r.port.vip = settled
		r.port.facts[KindKeepalived] = with(updated(), func(f *ServiceFacts) { f.Tasks = f.Tasks[:1] })
		r.passes(t, 2)
		r.at(t, written, limit)
		r.want(t, "the first attempt", KindKeepalived, "done", "failed timeout not_done")

		r.tryAgain(t, "a-keepalived-n2")
		r.step(t)
		opened := r.clock.Now()
		r.port.facts[KindKeepalived] = updated()
		r.port.vip = standby
		r.passes(t, 2)
		r.want(t, "a moment later", KindKeepalived, "done", "verifying")
		if last := r.port.vipSince[len(r.port.vipSince)-1]; !last.Equal(opened) {
			t.Errorf("the verdict was asked about since %v, want since the part was opened again at %v", last, opened)
		}
		r.at(t, opened, limit-time.Second)
		r.want(t, "just before its own limit", KindKeepalived, "done", "verifying")
		r.port.vip = settled
		r.step(t)
		r.want(t, "settled", KindKeepalived, "done", "done")
	})

	// halfDone is a swarm whose first node has its new agent, and whose second is not back.
	halfDone := func() AgentFacts {
		return swarmOf(agentNew, 11, UpdateCompleted, agentOn("n1", "0.5.1"), offline("n2"))
	}
	firstAgents := func(t *testing.T) *agentRig {
		t.Helper()
		r, sent := openedSwarm(t)
		r.port.facts["a"] = halfDone()
		r.passes(t, 2)
		r.at(t, sent, twoAgents)
		r.want(t, "the first attempt", KindAgent, "done", "failed not_connected not_done")
		return r
	}
	t.Run("a swarm's agents, sent again", func(t *testing.T) {
		r := firstAgents(t)
		// The node is back with its old agent, so the updater has something to send.
		r.port.facts["a"] = swarmOf(agentNew, 20, UpdateCompleted, agentOn("n1", "0.5.1"), agentOn("n2", "0.5.0"))
		r.tryAgain(t, "a-agent-n2")
		r.step(t)
		again := r.clock.Now()
		if len(r.sent) != 2 {
			t.Fatalf("sent %v, want the message of the second attempt", r.sent)
		}
		rolling := swarmOf(agentNew, 21, UpdateUpdating, agentOn("n1", "0.5.1"), agentOn("n2", "0.5.0"))
		r.port.facts["a"] = rolling
		r.at(t, again, 5*time.Second)
		r.want(t, "rolling", KindAgent, "done", "updating")
		r.at(t, again, twoAgents-time.Second)
		r.want(t, "just before its own limit", KindAgent, "done", "updating")
		if len(r.port.putBacks) != 0 {
			t.Fatalf("the old image was sent into a healthy roll: %v", r.port.putBacks)
		}
		r.port.facts["a"] = swarmOf(agentNew, 21, UpdateCompleted, areOn()...)
		r.passes(t, 2)
		r.want(t, "through", KindAgent, "done", "done")
	})
	t.Run("a swarm's agents, nothing to send", func(t *testing.T) {
		r := firstAgents(t)
		r.tryAgain(t, "a-agent-n2")
		r.step(t)
		r.want(t, "waited for", KindAgent, "done", "queued")
		r.at(t, r.clock.Now(), NotWrittenFor-time.Second)
		r.port.facts["a"] = swarmOf(agentNew, 11, UpdateCompleted, agentOn("n1", "0.5.1"), agentOn("n2", "0.5.1"))
		r.passes(t, 1)
		opened := r.clock.Now()
		r.want(t, "opened again", KindAgent, "done", "updating")
		// It goes away once more: there is nothing to send, and it has the limit to come back.
		r.port.facts["a"] = halfDone()
		r.at(t, opened, twoAgents-time.Second)
		r.want(t, "just before its own limit", KindAgent, "done", "verifying waiting_reconnect")
		r.at(t, opened, twoAgents)
		r.passes(t, 1)
		if got := r.row(t, "a-agent-n2"); got.State != StateFailed || got.Reason != ReasonNotConnected || len(r.port.putBacks) != 0 {
			t.Errorf("at the limit the row is %s %s and the put backs are %v", got.State, got.Reason, r.port.putBacks)
		}
	})
}

// TestAttemptsOfAPartAreOne: rows that are opened together are one attempt, also where the list made again put one that
// was never tried beside one that was. Else one of them would count as claimed and the other as not.
func TestAttemptsOfAPartAreOne(t *testing.T) {
	r := newStageRig(t, swarmProxy)
	if _, err := r.db.Write.Exec(`UPDATE rollout_components SET attempt = 1 WHERE node_id = 'n1'`); err != nil {
		t.Fatal(err)
	}
	r.port.facts[KindProxy] = before()
	r.step(t)
	r.want(t, "opened", KindProxy, "updating", "updating")
	r.claim(t, KindProxy, 10)
	for _, row := range r.rows(t) {
		if row.Attempt != 1 || !row.SentAt.Equal(r.clock.Now()) || row.ServiceVersion != 10 {
			t.Errorf("node %s: attempt %d, claimed at %v of index %d", row.NodeID, row.Attempt, row.SentAt, row.ServiceVersion)
		}
	}
}
