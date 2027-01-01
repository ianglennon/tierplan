// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/rollout"
)

// TestOneOpenRun: the database holds that one rollout can be open, and that open says what the state says (D-26).
func TestOneOpenRun(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	add := func(run rollout.Run) error {
		return r.s.InTx(ctx, func(tx *sql.Tx) error { return r.s.InsertRun(ctx, tx, run) })
	}
	open := []rollout.RunState{rollout.RunServer, rollout.RunRunning, rollout.RunHalted}
	for _, first := range open {
		for _, second := range open {
			r.reset(t)
			if err := add(newRun("run1", first)); err != nil {
				t.Fatal(err)
			}
			if err := add(newRun("run2", second)); err == nil {
				t.Errorf("a second open run in %s beside one in %s was written", second, first)
			}
		}
	}

	// Closed runs can be many, and a closed one cannot be opened beside an open one.
	r.reset(t)
	for _, c := range []struct {
		id    string
		state rollout.RunState
	}{{"run1", rollout.RunDone}, {"run2", rollout.RunDone}, {"run3", rollout.RunSuperseded}, {"run4", rollout.RunRunning}} {
		if err := add(newRun(c.id, c.state)); err != nil {
			t.Fatalf("%s: %v", c.id, err)
		}
	}
	if _, err := inTx(r.s, func(tx *sql.Tx) (bool, error) {
		return r.s.MoveRun(ctx, tx, "run3", rollout.RunSuperseded, rollout.RunMove{To: rollout.RunHalted, At: t0})
	}); err == nil {
		t.Error("a superseded run was halted again beside a running one")
	}

	// open is tied to the state.
	for _, c := range []struct {
		state rollout.RunState
		flag  int
	}{{rollout.RunRunning, 0}, {rollout.RunDone, 1}, {rollout.RunServer, 2}} {
		r.reset(t)
		_, err := r.db.Write.Exec(`INSERT INTO rollout_runs (id, update_id, from_version, to_version, state, open, created_at, updated_at)
			VALUES ('x', 'x', 'v1', 'v2', ?, ?, 1, 1)`, c.state, c.flag)
		if err == nil {
			t.Errorf("state %s with open = %d was written", c.state, c.flag)
		}
	}
}

// TestNoRollout: with none there is no run and no row, and every reader says so without an error (FLEET-02).
func TestNoRollout(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	for name, read := range map[string]func() (rollout.Run, bool, error){
		"Latest":      func() (rollout.Run, bool, error) { return r.s.Latest(ctx, nil) },
		"Newest":      func() (rollout.Run, bool, error) { return r.s.Newest(ctx, nil) },
		"OpenRun":     func() (rollout.Run, bool, error) { return r.s.OpenRun(ctx, nil) },
		"RunByID":     func() (rollout.Run, bool, error) { return r.s.RunByID(ctx, nil, "none") },
		"RunByUpdate": func() (rollout.Run, bool, error) { return r.s.RunByUpdate(ctx, nil, "none") },
	} {
		if run, found, err := read(); found || err != nil || run != (rollout.Run{}) {
			t.Errorf("%s: %+v, %v, %v", name, run, found, err)
		}
	}
	if rows, err := r.s.Rows(ctx, nil, "none"); err != nil || len(rows) != 0 {
		t.Errorf("Rows: %v, %v", rows, err)
	}
	for _, kind := range kinds {
		r.check(t, "no rollout", kind, "node1", open)
	}
}

// TestRowsComeInOrder: rows are read in the order of their ordinal, which is unique in the run (FLEET-02).
func TestRowsComeInOrder(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	var rows []rollout.Row
	for _, n := range []int64{3, 1, 10, 2} {
		row := part(rollout.KindProxy, rollout.StateQueued)
		row.Ordinal = n
		rows = append(rows, row)
	}
	insert(t, r.s, newRun("run1", rollout.RunRunning), rows...)
	var got []int64
	for _, row := range rowsOf(t, r.s, "run1") {
		got = append(got, row.Ordinal)
	}
	if len(got) != 4 || got[0] != 1 || got[1] != 2 || got[2] != 3 || got[3] != 10 {
		t.Errorf("ordinals read as %v", got)
	}
	twice := part(rollout.KindProxy, rollout.StateQueued)
	twice.ID, twice.RunID, twice.Ordinal = "twice", "run1", 2
	if err := r.s.InTx(ctx, func(tx *sql.Tx) error { return r.s.InsertRow(ctx, tx, twice) }); err == nil {
		t.Error("a second row with the ordinal 2 was written")
	}
}

// TestTransitionsSayWhetherTheyChanged: each is a conditional write that records its times.
func TestTransitionsSayWhetherTheyChanged(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	row := part(rollout.KindProxy, rollout.StateQueued)
	row.ID = "row1"
	insert(t, r.s, newRun("run1", rollout.RunServer), row)
	at := func(n int) time.Time { return t0.Add(time.Duration(n) * time.Minute) }
	move := func(from rollout.RunState, m rollout.RunMove) func(*sql.Tx) (bool, error) {
		return func(tx *sql.Tx) (bool, error) { return r.s.MoveRun(ctx, tx, "run1", from, m) }
	}
	read := func() rollout.Run {
		t.Helper()
		run, found, err := r.s.RunByID(ctx, nil, "run1")
		if err != nil || !found {
			t.Fatal(found, err)
		}
		return run
	}

	must(t, r.s, false, "from a state it is not in", move(rollout.RunHalted, rollout.RunMove{To: rollout.RunRunning, At: at(1)}))
	must(t, r.s, true, "running", move(rollout.RunServer, rollout.RunMove{To: rollout.RunRunning, At: at(1)}))
	must(t, r.s, true, "halted", move(rollout.RunRunning, rollout.RunMove{To: rollout.RunHalted, At: at(2)}))
	if run := read(); !run.StartedAt.Equal(at(1)) || !run.HaltedAt.Equal(at(2)) || !run.UpdatedAt.Equal(at(2)) || !run.EndedAt.IsZero() {
		t.Errorf("halted: %+v", run)
	}
	// A later update closes it, and its failure at the server halts it again, since the time it halted first (D-48).
	must(t, r.s, true, "superseded", move(rollout.RunHalted, rollout.RunMove{To: rollout.RunSuperseded, At: at(3), SupersededBy: "run2"}))
	if run := read(); run.SupersededBy != "run2" || !run.EndedAt.Equal(at(3)) {
		t.Errorf("superseded: %+v", run)
	}
	must(t, r.s, true, "halted again", move(rollout.RunSuperseded, rollout.RunMove{To: rollout.RunHalted, At: at(4)}))
	if run := read(); run.SupersededBy != "" || !run.EndedAt.IsZero() || !run.HaltedAt.Equal(at(2)) {
		t.Errorf("halted again: %+v", run)
	}
	// A second halt has its own time.
	must(t, r.s, true, "running again", move(rollout.RunHalted, rollout.RunMove{To: rollout.RunRunning, At: at(5)}))
	must(t, r.s, true, "halted a second time", move(rollout.RunRunning, rollout.RunMove{To: rollout.RunHalted, At: at(6)}))
	if run := read(); !run.HaltedAt.Equal(at(6)) || !run.StartedAt.Equal(at(1)) {
		t.Errorf("halted a second time: %+v", run)
	}

	dismiss := func(tx *sql.Tx) (bool, error) { return r.s.DismissRun(ctx, tx, "run1", at(8)) }
	must(t, r.s, false, "dismiss a halted run", dismiss)
	must(t, r.s, true, "ended", move(rollout.RunHalted, rollout.RunMove{To: rollout.RunEnded, At: at(7), EndedBy: "alice"}))
	must(t, r.s, true, "dismiss", dismiss)
	must(t, r.s, false, "dismiss twice", dismiss)
	if run := read(); run.EndedBy != "alice" || !run.EndedAt.Equal(at(7)) || !run.DismissedAt.Equal(at(8)) {
		t.Errorf("ended: %+v", run)
	}

	rowMove := func(from rollout.RowState, m rollout.RowMove) func(*sql.Tx) (bool, error) {
		return func(tx *sql.Tx) (bool, error) { return r.s.MoveRow(ctx, tx, "row1", from, m) }
	}
	record := func(f rollout.Row) func(*sql.Tx) (bool, error) {
		f.ID = "row1"
		return func(tx *sql.Tx) (bool, error) { return r.s.RecordRow(ctx, tx, f) }
	}
	must(t, r.s, false, "a row from a state it is not in", rowMove(rollout.StateUpdating, rollout.RowMove{To: rollout.StateDone, At: at(1)}))
	facts := rollout.Row{
		NodeName: "node-1", ServiceName: "tierplan_proxy", ServiceVersion: 41, ConnectedBefore: true, ServesTierPlan: true,
		FromVersion: oldVersion, FromImage: "ingress:v0.5.0", FromDigest: "sha256:aa", ToVersion: newVersion,
		ToImage: "ingress:v0.5.1", ToDigest: "sha256:bb", Scanner: "sha256:cc",
	}
	must(t, r.s, true, "facts", record(facts))
	must(t, r.s, true, "updating", rowMove(rollout.StateQueued, rollout.RowMove{To: rollout.StateUpdating, Note: rollout.NoteWaitingStandby, At: at(1)}))
	must(t, r.s, true, "a note", rowMove(rollout.StateUpdating, rollout.RowMove{To: rollout.StateUpdating, Note: rollout.NoteRollingBack, At: at(2)}))
	if _, err := r.db.Write.Exec(`UPDATE rollout_components SET sent_at = 1 WHERE id = 'row1'`); err != nil {
		t.Fatal(err)
	}
	later := facts
	later.ServiceVersion = 99
	must(t, r.s, true, "facts after the claim", record(later))
	must(t, r.s, false, "failed, decided before the claim", rowMove(rollout.StateUpdating, rollout.RowMove{
		To: rollout.StateFailed, Reason: rollout.ReasonTimeout, At: at(3),
	}))
	must(t, r.s, true, "failed", rowMove(rollout.StateUpdating, rollout.RowMove{
		To: rollout.StateFailed, Reason: rollout.ReasonNotReady, Rollback: rollout.RolledBackUnchanged, At: at(3), ClaimedAt: time.Unix(0, 1),
	}))
	got := rowsOf(t, r.s, "run1")[0]
	if got.ServiceVersion != 41 {
		t.Errorf("the version index of a claimed write became %d, want 41", got.ServiceVersion)
	}
	if got.State != rollout.StateFailed || got.Reason != rollout.ReasonNotReady || got.Note != "" || got.Rollback != rollout.RolledBackUnchanged ||
		!got.StartedAt.Equal(at(1)) || !got.EndedAt.Equal(at(3)) {
		t.Errorf("failed row: %+v", got)
	}
	want := facts
	want.ID, want.RunID, want.Ordinal, want.EnvID, want.Kind, want.NodeID = "row1", "run1", 1, "env1", rollout.KindProxy, "node1"
	want.State, want.Reason, want.Rollback = got.State, got.Reason, got.Rollback
	want.SentAt, want.StartedAt, want.EndedAt = got.SentAt, got.StartedAt, got.EndedAt
	if got != want {
		t.Errorf("row read back:\n got %+v\nwant %+v", got, want)
	}

	// The rows go with their run.
	r.reset(t)
	if rows := rowsOf(t, r.s, "run1"); len(rows) != 0 {
		t.Errorf("rows without a run: %v", rows)
	}
}
