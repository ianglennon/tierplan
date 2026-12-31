// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package agents_test

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/agents"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/proto/wire"
)

const (
	// holdServer is the version of the server a held rig stands for, and holdAgent the version of an agent behind it.
	holdServer = "v0.5.1"
	holdAgent  = "0.5.0"
)

var holdAt = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// holdRig is an updater rig of a server at holdServer whose updater asks the gate of its own database.
type holdRig struct {
	*updRig
	runs *rollout.Store
}

func newHoldRig(t *testing.T) *holdRig {
	t.Helper()
	r := &holdRig{updRig: newUpdRig(t, holdServer)}
	r.runs = rollout.NewStore(r.st)
	r.upd.WithHold(r.gate(holdServer))
	return r
}

func (r *holdRig) gate(version string) *rollout.Holds {
	return rollout.NewHolds(r.st, version, slog.New(slog.DiscardHandler))
}

// restart replaces the updater with a new one on the same database, of a server at version: what the old one kept in
// memory is gone, as after a restart of the server.
func (r *holdRig) restart(t *testing.T, version string) {
	t.Helper()
	r.upd.Close()
	r.upd = agents.NewUpdater(r.svc, r.hub, func(envID string) (string, bool) {
		r.mgrMu.Lock()
		defer r.mgrMu.Unlock()
		id := r.mgr[envID]
		return id, id != ""
	}, version, func() time.Time { return r.clock }).
		WithTimeouts(time.Hour, time.Hour, time.Hour).
		WithHold(r.gate(version))
	t.Cleanup(r.upd.Close)
}

// agentRow is the row of an agent of this rig's environment.
func (r *holdRig) agentRow(agentID string, state rollout.RowState) rollout.Row {
	return rollout.Row{
		ID: "row-" + agentID, EnvID: r.env, EnvName: "Production", Kind: rollout.KindAgent, NodeID: agentID,
		NodeName: "node-" + agentID, State: state,
	}
}

// proxyRow is the row of the proxies of this rig's environment, which is what the agents wait for.
func (r *holdRig) proxyRow(state rollout.RowState) rollout.Row {
	return rollout.Row{ID: "row-proxy", EnvID: r.env, EnvName: "Production", Kind: rollout.KindProxy, NodeID: "n1", State: state}
}

// run writes a rollout to holdServer in state, with its rows in their order. It replaces what was there.
func (r *holdRig) run(t *testing.T, state rollout.RunState, rows ...rollout.Row) {
	t.Helper()
	if _, err := r.st.Write.Exec(`DELETE FROM rollout_runs`); err != nil {
		t.Fatal(err)
	}
	err := r.runs.InTx(r.ctx, func(tx *sql.Tx) error {
		run := rollout.Run{
			ID: "run-1", UpdateID: "up-1", FromVersion: "v0.5.0", ToVersion: holdServer, State: state,
			CreatedAt: holdAt, UpdatedAt: holdAt,
		}
		if err := r.runs.InsertRun(r.ctx, tx, run); err != nil {
			return err
		}
		for i, row := range rows {
			row.RunID, row.Ordinal = run.ID, int64(i+1)
			if err := r.runs.InsertRow(r.ctx, tx, row); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func (r *holdRig) moveRun(t *testing.T, from, to rollout.RunState) {
	t.Helper()
	err := r.runs.InTx(r.ctx, func(tx *sql.Tx) error {
		ok, err := r.runs.MoveRun(r.ctx, tx, "run-1", from, rollout.RunMove{To: to, At: holdAt})
		if err == nil && !ok {
			t.Errorf("the run was not in %s", from)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func (r *holdRig) moveRow(t *testing.T, id string, from, to rollout.RowState, reason rollout.Reason) {
	t.Helper()
	err := r.runs.InTx(r.ctx, func(tx *sql.Tx) error {
		rows, err := r.runs.Rows(r.ctx, tx, "run-1")
		if err != nil {
			return err
		}
		move := rollout.RowMove{To: to, Reason: reason, At: holdAt}
		for _, row := range rows {
			if row.ID == id {
				move.ClaimedAt = row.SentAt
			}
		}
		ok, err := r.runs.MoveRow(r.ctx, tx, id, from, move)
		if err == nil && !ok {
			t.Errorf("row %s was not in %s", id, from)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// claimed says whether the write of the row's attempt is claimed.
func (r *holdRig) claimed(t *testing.T, id string) bool {
	t.Helper()
	rows, err := r.runs.Rows(r.ctx, nil, "run-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.ID == id {
			return !row.SentAt.IsZero()
		}
	}
	t.Fatalf("no row %s", id)
	return false
}

// wantSent asserts to which agents updates have been written, in their order.
func (r *holdRig) wantSent(t *testing.T, when string, want ...string) {
	t.Helper()
	if got := r.hub.sentTo(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("%s: updates sent to %v, want %v", when, got, want)
	}
}

// refuse answers the last update with the agent's refusal.
func (r *holdRig) refuse(t *testing.T) {
	t.Helper()
	last := r.hub.last(t)
	r.upd.HandleResult(last.AgentID, wire.UpdateResult{ID: last.Msg.ID, OK: false, Error: wire.UpdateErrFailed})
}

// everyWay is every way the automatic rules are applied to the connected agents: a connect of each, a sweep, and an admin
// switching automatic updates off and on again.
func (r *holdRig) everyWay(t *testing.T, as ...agents.Agent) {
	t.Helper()
	r.connect(as...)
	r.upd.Sweep(r.env)
	for _, on := range []bool{false, true} {
		if err := r.svc.SetAutoUpdate(r.ctx, audit.SystemCLI, r.env, on, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	r.upd.Sweep(r.env)
}

// TestUpdaterHeld: while the rollout has not opened an agent's part nothing sends it an update by itself (D-03, D-06).
func TestUpdaterHeld(t *testing.T) {
	for _, state := range []rollout.RunState{rollout.RunServer, rollout.RunHalted, rollout.RunRunning} {
		t.Run("a swarm, run "+string(state), func(t *testing.T) {
			r := newHoldRig(t)
			r.leader("m1")
			swarm := []agents.Agent{r.manager("m1", holdAgent), r.worker("w1", holdAgent)}
			rows := []rollout.Row{r.agentRow("m1", rollout.StateQueued), r.agentRow("w1", rollout.StateQueued)}
			if state == rollout.RunHalted {
				rows = append(rows, r.proxyRow(rollout.StateFailed))
			}
			r.run(t, state, rows...)

			r.everyWay(t, swarm...)
			r.wantSent(t, "held")
			for _, a := range swarm {
				if got := r.state(a.ID); got != agents.UpdateIdle {
					t.Errorf("state of %s = %q, want idle", a.ID, got)
				}
			}
			if audited := r.auditRows(t, audit.ActionAgentUpdated); len(audited) != 0 {
				t.Errorf("agent.updated rows = %v, want none", audited)
			}
		})
	}

	t.Run("standalone hosts are asked one by one", func(t *testing.T) {
		r := newHoldRig(t)
		r.run(t, rollout.RunRunning, r.agentRow("a1", rollout.StateUpdating), r.agentRow("a2", rollout.StateQueued))

		// a3 has no row, as a host that was enrolled after the start.
		r.everyWay(t, r.standalone("a2", holdAgent, true), r.standalone("a1", holdAgent, true), r.standalone("a3", holdAgent, true))
		r.wantSent(t, "one open row", "a1")
	})

	t.Run("one debug line per pass and nothing louder", func(t *testing.T) {
		r := newHoldRig(t)
		var mu sync.Mutex
		var out bytes.Buffer
		r.upd.WithLogger(slog.New(slog.NewTextHandler(lockedWriter{&mu, &out}, &slog.HandlerOptions{Level: slog.LevelDebug})))
		r.leader("m1")
		r.run(t, rollout.RunRunning, r.agentRow("m1", rollout.StateQueued))
		r.hub.set(r.env, r.manager("m1", holdAgent))

		r.upd.Sweep(r.env)
		mu.Lock()
		defer mu.Unlock()
		if got := out.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "level=DEBUG") {
			t.Errorf("logged %q, want one debug line", got)
		}
	})
}

// lockedWriter keeps the writes of a logger and the read of a test apart.
type lockedWriter struct {
	mu  *sync.Mutex
	out *bytes.Buffer
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.out.Write(p)
}

// TestUpdaterOpensOnce: a part that the rollout opened is sent one update per attempt, which the database records (D-02,
// D-29).
func TestUpdaterOpensOnce(t *testing.T) {
	t.Run("once, also after a refusal and a restart", func(t *testing.T) {
		r := newHoldRig(t)
		r.run(t, rollout.RunRunning, r.agentRow("a1", rollout.StateUpdating))
		old := r.standalone("a1", holdAgent, true)

		r.connect(old)
		r.wantSent(t, "opened", "a1")
		if !r.claimed(t, "row-a1") {
			t.Fatal("the send is not recorded on the row")
		}
		r.refuse(t)
		if !r.claimed(t, "row-a1") {
			t.Fatal("an agent's refusal gave the claim back")
		}
		r.everyWay(t, old)
		r.wantSent(t, "after the refusal", "a1")
		r.restart(t, holdServer)
		r.everyWay(t, old)
		r.wantSent(t, "after a restart", "a1")
	})

	t.Run("an earlier try in memory does not stand in the way", func(t *testing.T) {
		r := newHoldRig(t)
		old := r.standalone("a1", holdAgent, true)
		r.connect(old)
		r.wantSent(t, "without a rollout", "a1")
		r.refuse(t)

		r.run(t, rollout.RunRunning, r.agentRow("a1", rollout.StateUpdating))
		r.upd.Sweep(r.env)
		r.wantSent(t, "opened", "a1", "a1")
		r.refuse(t)
		r.upd.Sweep(r.env)
		r.wantSent(t, "swept again", "a1", "a1")

		// Try again: the next attempt has its own write.
		r.moveRow(t, "row-a1", rollout.StateUpdating, rollout.StateFailed, rollout.ReasonNotStarted)
		err := r.runs.InTx(r.ctx, func(tx *sql.Tx) error {
			_, err := r.runs.RequeuePart(r.ctx, tx, rollout.PartKey{RunID: "run-1", EnvID: r.env, Kind: rollout.KindAgent, NodeID: "a1"})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		r.upd.Sweep(r.env)
		r.wantSent(t, "queued for the next attempt", "a1", "a1")
		r.moveRow(t, "row-a1", rollout.StateQueued, rollout.StateUpdating, "")
		r.upd.Sweep(r.env)
		r.wantSent(t, "the next attempt", "a1", "a1", "a1")
	})

	t.Run("a swarm gets one message, whoever asks at once", func(t *testing.T) {
		r := newHoldRig(t)
		r.leader("m1")
		swarm := []agents.Agent{r.manager("m1", holdAgent), r.worker("w1", holdAgent)}
		r.run(t, rollout.RunRunning, r.agentRow("m1", rollout.StateUpdating), r.agentRow("w1", rollout.StateUpdating))
		r.hub.set(r.env, swarm...)

		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 10 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				r.upd.Sweep(r.env)
			}()
		}
		close(start)
		wg.Wait()
		r.wantSent(t, "ten sweeps at once", "m1")
		if !r.claimed(t, "row-m1") || !r.claimed(t, "row-w1") {
			t.Error("the send is not recorded on every row of the part")
		}
		r.refuse(t)
		r.restart(t, holdServer)
		r.everyWay(t, swarm...)
		r.wantSent(t, "after a restart", "m1")
	})

	t.Run("a message that could not be written gives the claim back", func(t *testing.T) {
		r := newHoldRig(t)
		r.run(t, rollout.RunRunning, r.agentRow("a1", rollout.StateUpdating))
		old := r.standalone("a1", holdAgent, true)

		r.hub.sendErr = fmt.Errorf("%w: %w", tunnel.ErrAgentGone, tunnel.ErrNotWritten)
		r.connect(old)
		r.wantSent(t, "the write failed")
		if r.claimed(t, "row-a1") {
			t.Fatal("the claim is kept although nothing was sent")
		}
		r.hub.sendErr = nil
		r.upd.Sweep(r.env)
		r.wantSent(t, "the next sweep", "a1")
		if !r.claimed(t, "row-a1") {
			t.Fatal("the send is not recorded on the row")
		}
	})

	t.Run("a message that may have left is not sent again", func(t *testing.T) {
		r := newHoldRig(t)
		r.run(t, rollout.RunRunning, r.agentRow("a1", rollout.StateUpdating))
		old := r.standalone("a1", holdAgent, true)

		r.hub.sendErr = fmt.Errorf("%w: write: deadline exceeded", tunnel.ErrAgentGone)
		r.connect(old)
		if !r.claimed(t, "row-a1") {
			t.Fatal("the claim was given back although the message may have arrived")
		}
		r.hub.sendErr = nil
		r.upd.Sweep(r.env)
		r.connect(old)
		r.wantSent(t, "after a write that failed part-way")
	})

	t.Run("a time-out keeps the claim", func(t *testing.T) {
		r := newHoldRig(t)
		r.upd.WithTimeouts(time.Millisecond, 0, 0)
		r.run(t, rollout.RunRunning, r.agentRow("a1", rollout.StateUpdating))

		r.connect(r.standalone("a1", holdAgent, true))
		r.awaitFailed(t, "a1", "failed:"+agents.ReasonNoAnswer, 1)
		if !r.claimed(t, "row-a1") {
			t.Fatal("a time-out gave the claim back")
		}
		r.restart(t, holdServer)
		r.upd.Sweep(r.env)
		r.wantSent(t, "after the time-out", "a1")
	})
}

// TestUpdaterAfterAFailure: what the rollout recorded as failed is not started again by the updater itself (D-07, D-16),
// until an admin ends the rollout (D-50) or the server moves on (D-17).
func TestUpdaterAfterAFailure(t *testing.T) {
	skipped := func(r *holdRig, id string) rollout.Row {
		row := r.agentRow(id, rollout.StateSkipped)
		row.Reason = rollout.ReasonAfterFailure
		return row
	}

	t.Run("a finished run holds what was skipped, also after a restart", func(t *testing.T) {
		r := newHoldRig(t)
		r.leader("m1")
		swarm := []agents.Agent{r.manager("m1", holdAgent), r.worker("w1", holdAgent)}
		r.run(t, rollout.RunDone, skipped(r, "m1"), skipped(r, "w1"))

		r.everyWay(t, swarm...)
		r.restart(t, holdServer)
		r.everyWay(t, swarm...)
		r.wantSent(t, "skipped after a failure")

		// The server runs another version than the run's target: the hold has had its time.
		r.restart(t, "v0.5.2")
		r.connect(swarm...)
		r.wantSent(t, "the server moved on", "m1")
	})

	t.Run("an ended run lets go at the next sweep, without a restart", func(t *testing.T) {
		r := newHoldRig(t)
		r.run(t, rollout.RunRunning, r.agentRow("a1", rollout.StateUpdating))
		r.connect(r.standalone("a1", holdAgent, true))
		r.wantSent(t, "opened", "a1")

		// The agent refuses, the rollout halts, an admin skips the host and ends the rollout.
		r.refuse(t)
		r.moveRow(t, "row-a1", rollout.StateUpdating, rollout.StateFailed, rollout.ReasonNotStarted)
		r.moveRun(t, rollout.RunRunning, rollout.RunHalted)
		r.upd.Sweep(r.env)
		r.moveRow(t, "row-a1", rollout.StateFailed, rollout.StateSkipped, rollout.ReasonAfterFailure)
		r.upd.Sweep(r.env)
		r.wantSent(t, "halted, then skipped", "a1")

		r.moveRun(t, rollout.RunHalted, rollout.RunEnded)
		r.upd.Sweep(r.env)
		r.wantSent(t, "ended", "a1", "a1")
		// From here it is tried as without a rollout: once.
		r.refuse(t)
		r.everyWay(t, r.standalone("a1", holdAgent, true))
		r.wantSent(t, "swept again", "a1", "a1")
	})
}

// TestUpdaterHeldWhenUnread: a gate that cannot be read is shut (D-44). The updater's own database is readable, so only
// the gate's answer keeps it from sending.
func TestUpdaterHeldWhenUnread(t *testing.T) {
	gone := storetest.New(t)
	unread := rollout.NewHolds(gone, holdServer, slog.New(slog.DiscardHandler))
	if err := gone.Close(); err != nil {
		t.Fatal(err)
	}

	t.Run("by itself, a swarm", func(t *testing.T) {
		r := newHoldRig(t)
		r.upd.WithHold(unread)
		r.leader("m1")
		r.everyWay(t, r.manager("m1", holdAgent), r.worker("w1", holdAgent))
		r.wantSent(t, "unread")
	})

	t.Run("by itself, a standalone host", func(t *testing.T) {
		r := newHoldRig(t)
		r.upd.WithHold(unread)
		r.everyWay(t, r.standalone("a1", holdAgent, true))
		r.wantSent(t, "unread")
	})

	t.Run("by hand", func(t *testing.T) {
		r := newHoldRig(t)
		r.upd.WithHold(unread)
		a := r.host(t, "node-1", holdAgent)
		r.hub.set(r.env, a)
		r.wantRefused(t, "unread", a.ID)
		r.wantSent(t, "unread")
	})
}

// person is the admin who updates by hand.
var person = audit.Actor{Type: audit.ActorUser, ID: "u-1", Name: "ada"}

// host records the agent of a standalone host in the rig's environment and answers it as a connected one of version. It
// writes the rows itself: an environment enrols one host only, and the updater takes as many as it is told of.
func (r *holdRig) host(t *testing.T, name, version string) agents.Agent {
	t.Helper()
	if _, err := r.st.Write.Exec(`UPDATE environments SET env_type = 'standalone' WHERE id = ?`, r.env); err != nil {
		t.Fatal(err)
	}
	if _, err := r.st.Write.Exec(`INSERT INTO agents (id, env_id, name, role, engine_id, public_key, cert_serial,
		cert_fingerprint, cert_not_after, agent_version, status, created_at)
		VALUES (?, ?, ?, 'standalone', ?, x'00', '1', 'f', 1, ?, 'active', 1)`,
		"agent-"+name, r.env, name, "ENG:"+name, version); err != nil {
		t.Fatal(err)
	}
	return agents.Agent{ID: "agent-" + name, EnvID: r.env, Node: name, Version: version, Role: "standalone", SelfUpdate: true}
}

// swarmNode enrols the agent of one node of the rig's swarm and answers it as a connected one behind the server.
func (r *holdRig) swarmNode(t *testing.T, node, role string) agents.Agent {
	t.Helper()
	req := newProof(t, "tierplan.example").request(r.token)
	req.Facts.Hostname = node
	req.Facts.EngineID = "ENG:" + node
	req.Facts.Swarm = &wire.SwarmFacts{State: "active", NodeID: node, ClusterID: "cl-1", Control: role == "manager"}
	res, err := r.svc.Enrol(r.ctx, req)
	if err != nil {
		t.Fatalf("Enrol: %v", err)
	}
	return agents.Agent{ID: res.AgentID, EnvID: r.env, Node: node, Version: holdAgent, Role: role, SelfUpdate: true}
}

// wantRefused asserts that the rollout refuses both ways of updating by hand, and that the refusal is no audit entry.
func (r *holdRig) wantRefused(t *testing.T, when, agentID string) {
	t.Helper()
	before := count(t, r.st, `SELECT COUNT(*) FROM audit_log`)
	if err := r.upd.UpdateAgent(r.ctx, person, r.env, agentID, "", ""); !errors.Is(err, agents.ErrRolloutHolds) {
		t.Errorf("%s: UpdateAgent: %v, want ErrRolloutHolds", when, err)
	}
	if n, err := r.upd.UpdateAll(r.ctx, person, r.env, "", ""); n != 0 || !errors.Is(err, agents.ErrRolloutHolds) {
		t.Errorf("%s: UpdateAll: %d, %v; want 0, ErrRolloutHolds", when, n, err)
	}
	if after := count(t, r.st, `SELECT COUNT(*) FROM audit_log`); after != before {
		t.Errorf("%s: %d audit entries for a refusal", when, after-before)
	}
}

// TestUpdateByHandIsRefused: no click brings an agent forward before the rollout has reached it (D-07).
func TestUpdateByHandIsRefused(t *testing.T) {
	t.Run("a swarm", func(t *testing.T) {
		r := newHoldRig(t)
		m1, w1 := r.swarmNode(t, "n1", "manager"), r.swarmNode(t, "n2", "worker")
		r.leader(m1.ID)
		r.run(t, rollout.RunRunning, r.proxyRow(rollout.StateUpdating),
			r.agentRow(m1.ID, rollout.StateQueued), r.agentRow(w1.ID, rollout.StateQueued))

		// The reason comes before every other one: nothing connected, one up to date, a host that refuses, no manager.
		r.wantRefused(t, "nothing connected", m1.ID)
		current, off := m1, m1
		current.Version, off.SelfUpdate = "0.5.1", false
		for name, connected := range map[string][]agents.Agent{
			"behind": {m1, w1}, "up to date": {current, w1}, "self-update off": {off, w1}, "no manager": {w1},
		} {
			r.hub.set(r.env, connected...)
			r.wantRefused(t, name, m1.ID)
		}
		r.wantSent(t, "refused")
		if got := r.state(m1.ID); got != agents.UpdateIdle {
			t.Errorf("state = %q, want idle", got)
		}

		// Unknown and revoked agents are told as they are.
		if err := r.upd.UpdateAgent(r.ctx, person, r.env, "nobody", "", ""); !errors.Is(err, agents.ErrAgentNotFound) {
			t.Errorf("an unknown agent: %v, want ErrAgentNotFound", err)
		}
		if _, err := r.st.Write.Exec(`UPDATE agents SET status = 'revoked' WHERE id = ?`, w1.ID); err != nil {
			t.Fatal(err)
		}
		if err := r.upd.UpdateAgent(r.ctx, person, r.env, w1.ID, "", ""); !errors.Is(err, agents.ErrAlreadyRevoked) {
			t.Errorf("a revoked agent: %v, want ErrAlreadyRevoked", err)
		}
	})

	t.Run("standalone hosts, those that are allowed go", func(t *testing.T) {
		r := newHoldRig(t)
		waits, skipped := r.host(t, "node-1", holdAgent), r.host(t, "node-2", holdAgent)
		r.run(t, rollout.RunRunning, r.agentRow(waits.ID, rollout.StateQueued), r.agentRow(skipped.ID, rollout.StateSkipped))

		// With nothing connected a host that is allowed makes it "offline".
		if _, err := r.upd.UpdateAll(r.ctx, person, r.env, "", ""); !errors.Is(err, agents.ErrAgentOffline) {
			t.Errorf("nothing connected: %v, want ErrAgentOffline", err)
		}
		r.hub.set(r.env, waits, skipped)
		if err := r.upd.UpdateAgent(r.ctx, person, r.env, waits.ID, "", ""); !errors.Is(err, agents.ErrRolloutHolds) {
			t.Errorf("the host that waits: %v, want ErrRolloutHolds", err)
		}
		if n, err := r.upd.UpdateAll(r.ctx, person, r.env, "", ""); n != 1 || err != nil {
			t.Fatalf("UpdateAll: %d, %v; want 1", n, err)
		}
		r.wantSent(t, "the allowed one", skipped.ID)
		if rows := r.auditRows(t, audit.ActionAgentUpdated); len(rows) != 1 || rows[0]["actor"] != person.ID || rows[0]["details.mode"] != "manual" {
			t.Errorf("agent.updated rows = %v, want one by the admin", rows)
		}
	})

	t.Run("standalone hosts, none is allowed", func(t *testing.T) {
		r := newHoldRig(t)
		a, b := r.host(t, "node-1", holdAgent), r.host(t, "node-2", holdAgent)
		r.run(t, rollout.RunServer, r.agentRow(a.ID, rollout.StateQueued), r.agentRow(b.ID, rollout.StateQueued))
		r.wantRefused(t, "nothing connected", a.ID)
		r.hub.set(r.env, a, b)
		r.wantRefused(t, "connected", a.ID)
		r.wantSent(t, "refused")
	})
}

// TestUpdateByHandAfterASkip: what was skipped after a failure is a person's to update (D-16).
func TestUpdateByHandAfterASkip(t *testing.T) {
	for _, state := range []rollout.RunState{rollout.RunRunning, rollout.RunDone} {
		t.Run("a swarm, run "+string(state), func(t *testing.T) {
			r := newHoldRig(t)
			m1 := r.swarmNode(t, "n1", "manager")
			r.leader(m1.ID)
			row := r.agentRow(m1.ID, rollout.StateSkipped)
			row.Reason = rollout.ReasonAfterFailure
			r.run(t, state, row)

			r.everyWay(t, m1)
			r.wantSent(t, "not by itself")
			if err := r.upd.UpdateAgent(r.ctx, person, r.env, m1.ID, "", ""); err != nil {
				t.Fatalf("UpdateAgent: %v", err)
			}
			r.wantSent(t, "by hand", m1.ID)

			m1.Version = "0.5.1"
			r.connect(m1)
			if got := r.state(m1.ID); got != agents.UpdateIdle {
				t.Errorf("state = %q, want idle", got)
			}
			if err := r.upd.UpdateAgent(r.ctx, person, r.env, m1.ID, "", ""); !errors.Is(err, agents.ErrAgentUpToDate) {
				t.Errorf("after the update: %v, want ErrAgentUpToDate", err)
			}
		})
	}

	t.Run("a standalone host", func(t *testing.T) {
		r := newHoldRig(t)
		a := r.host(t, "node-1", holdAgent)
		row := r.agentRow(a.ID, rollout.StateSkipped)
		row.Reason = rollout.ReasonAfterFailure
		r.run(t, rollout.RunDone, row)
		r.connect(a)
		r.wantSent(t, "not by itself")

		if n, err := r.upd.UpdateAll(r.ctx, person, r.env, "", ""); n != 1 || err != nil {
			t.Fatalf("UpdateAll: %d, %v; want 1", n, err)
		}
		a.Version = "0.5.1"
		r.connect(a)
		// On the server's version nothing is held any more.
		v, err := r.gate(holdServer).Held(r.ctx, r.env, rollout.KindAgent, a.ID)
		if err != nil || v.HeldFor(true) {
			t.Errorf("the gate after the update: held %v, %v", v.HeldFor(true), err)
		}
		r.wantSent(t, "by hand", a.ID)
	})
}
