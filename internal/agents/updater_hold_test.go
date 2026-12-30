// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package agents_test

import (
	"bytes"
	"database/sql"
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
		ok, err := r.runs.MoveRow(r.ctx, tx, id, from, rollout.RowMove{To: to, Reason: reason, At: holdAt})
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

		r.hub.sendErr = tunnel.ErrAgentGone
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
}
