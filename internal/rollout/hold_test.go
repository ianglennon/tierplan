// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout_test

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/storetest"
)

const (
	oldVersion = "v0.5.0"
	newVersion = "v0.5.1"
)

var t0 = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// newRun is a run of the update from oldVersion to newVersion.
func newRun(id string, state rollout.RunState) rollout.Run {
	return rollout.Run{
		ID: id, UpdateID: "update-" + id, FromVersion: oldVersion, ToVersion: newVersion, State: state,
		CreatedAt: t0, UpdatedAt: t0,
	}
}

// insert writes a run and its rows. A row without an ID, a run or an ordinal gets them.
func insert(t *testing.T, s *rollout.Store, run rollout.Run, rows ...rollout.Row) {
	t.Helper()
	ctx := context.Background()
	err := s.InTx(ctx, func(tx *sql.Tx) error {
		if err := s.InsertRun(ctx, tx, run); err != nil {
			return err
		}
		for i, r := range rows {
			r.RunID = run.ID
			if r.Ordinal == 0 {
				r.Ordinal = int64(i + 1)
			}
			if r.ID == "" {
				r.ID = run.ID + "-" + string(rune('a'+i))
			}
			if err := s.InsertRow(ctx, tx, r); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func moveRun(t *testing.T, s *rollout.Store, id string, from, to rollout.RunState) {
	t.Helper()
	ctx := context.Background()
	err := s.InTx(ctx, func(tx *sql.Tx) error {
		ok, err := s.MoveRun(ctx, tx, id, from, rollout.RunMove{To: to, At: t0})
		if err == nil && !ok {
			t.Fatalf("run %s was not in %s", id, from)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func moveRow(t *testing.T, s *rollout.Store, id string, from, to rollout.RowState) {
	t.Helper()
	ctx := context.Background()
	err := s.InTx(ctx, func(tx *sql.Tx) error {
		var claimed int64
		if err := tx.QueryRowContext(ctx, `SELECT sent_at FROM rollout_components WHERE id = ?`, id).Scan(&claimed); err != nil {
			return err
		}
		move := rollout.RowMove{To: to, At: t0}
		if claimed != 0 {
			move.ClaimedAt = time.Unix(0, claimed)
		}
		ok, err := s.MoveRow(ctx, tx, id, from, move)
		if err == nil && !ok {
			t.Fatalf("row %s was not in %s", id, from)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func held(t *testing.T, h *rollout.Holds, envID string, kind rollout.Kind, nodeID string) rollout.Verdict {
	t.Helper()
	v, err := h.Held(context.Background(), envID, kind, nodeID)
	if err != nil {
		t.Fatalf("Held: %v", err)
	}
	return v
}

// answer is what a verdict says, without what it needs to claim.
type answer struct{ Held, Once, UntilCurrent, GoingBack bool }

func said(v rollout.Verdict) answer {
	return answer{Held: v.Held, Once: v.Once, UntilCurrent: v.UntilCurrent, GoingBack: v.GoingBack}
}

var (
	open = answer{}
	shut = answer{Held: true}
	once = answer{Once: true}
)

// TestHoldTracer goes from a stored run through the store to the gate's answer, on a real database.
func TestHoldTracer(t *testing.T) {
	ctx := context.Background()
	db := storetest.New(t)
	s := rollout.NewStore(db)
	h := rollout.NewHolds(db, newVersion, quiet())
	check := func(when string, want answer) rollout.Verdict {
		t.Helper()
		v := held(t, h, "env1", rollout.KindProxy, "node1")
		if got := said(v); got != want {
			t.Fatalf("%s: got %+v, want %+v", when, got, want)
		}
		return v
	}

	check("without a run", open)

	insert(t, s, newRun("run1", rollout.RunServer), rollout.Row{
		ID: "row1", EnvID: "env1", Kind: rollout.KindProxy, NodeID: "node1", State: rollout.StateQueued,
	})
	check("while the server is updated", shut)

	moveRun(t, s, "run1", rollout.RunServer, rollout.RunRunning)
	moveRow(t, s, "row1", rollout.StateQueued, rollout.StateUpdating)
	v := check("the part's turn", once)

	given, err := h.Claim(ctx, v, 7)
	if err != nil || !given {
		t.Fatalf("first claim: %v, %v", given, err)
	}
	given, err = h.Claim(ctx, v, 8)
	if err != nil || given {
		t.Fatalf("second claim: %v, %v", given, err)
	}
	rows, err := s.Rows(ctx, nil, "run1")
	if err != nil || len(rows) != 1 || rows[0].ServiceVersion != 7 || rows[0].SentAt.IsZero() {
		t.Fatalf("rows after the claim: %+v, %v", rows, err)
	}

	moveRow(t, s, "row1", rollout.StateUpdating, rollout.StateDone)
	moveRun(t, s, "run1", rollout.RunRunning, rollout.RunDone)
	check("the run is done", open)

	// The answers are the database's: another store on the same file gives the same.
	other, err := store.Open(ctx, filepath.Dir(db.Path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	again := rollout.NewHolds(other, newVersion, quiet())
	if got := said(held(t, again, "env1", rollout.KindProxy, "node1")); got != open {
		t.Fatalf("another store: %+v", got)
	}
	insert(t, s, newRun("run2", rollout.RunServer))
	if got := said(held(t, again, "env1", rollout.KindProxy, "node1")); got != shut {
		t.Fatalf("another store, after a new run: %+v", got)
	}
}

var (
	goingBack = answer{Held: true, GoingBack: true}
	// taken is a part under way whose one write was claimed: held, unless the live image is the server's own.
	taken    = answer{Held: true, Once: true, UntilCurrent: true}
	untilOwn = answer{Held: true, UntilCurrent: true}
)

var (
	runStates = []rollout.RunState{
		rollout.RunServer, rollout.RunRunning, rollout.RunHalted, rollout.RunDone, rollout.RunEnded, rollout.RunFailed,
		rollout.RunSuperseded,
	}
	rowStates = []rollout.RowState{
		rollout.StateQueued, rollout.StateUpdating, rollout.StateVerifying, rollout.StateDone, rollout.StateFailed,
		rollout.StateSkipped, rollout.StateManual,
	}
	kinds = []rollout.Kind{rollout.KindProxy, rollout.KindKeepalived, rollout.KindAgent}
)

// part is a row of kind in env1 in state, with the reason such a row carries.
func part(kind rollout.Kind, state rollout.RowState) rollout.Row {
	r := rollout.Row{EnvID: "env1", Kind: kind, NodeID: "node1", State: state}
	switch state {
	case rollout.StateSkipped:
		r.Reason = rollout.ReasonOffline
	case rollout.StateManual:
		r.Reason = rollout.ReasonTooOld
	case rollout.StateFailed:
		r.Reason = rollout.ReasonNotStarted
	}
	return r
}

// rig is one database for many cases.
type rig struct {
	db *store.Store
	s  *rollout.Store
	h  *rollout.Holds
}

func newRig(t *testing.T) rig {
	t.Helper()
	db := storetest.New(t)
	return rig{db: db, s: rollout.NewStore(db), h: rollout.NewHolds(db, newVersion, quiet())}
}

// reset forgets every rollout; the rows go with their runs.
func (r rig) reset(t *testing.T) {
	t.Helper()
	if _, err := r.db.Write.Exec(`DELETE FROM rollout_runs`); err != nil {
		t.Fatal(err)
	}
}

func (r rig) check(t *testing.T, name string, kind rollout.Kind, nodeID string, want answer) {
	t.Helper()
	if got := said(held(t, r.h, "env1", kind, nodeID)); got != want {
		t.Errorf("%s (%s): got %+v, want %+v", name, kind, got, want)
	}
}

// TestHeld is the gate's whole rule (54-04, "The gate's rule").
func TestHeld(t *testing.T) {
	r := newRig(t)

	// Every run state times every row state times every kind, on the server the update is to.
	every := func(a answer) map[rollout.RowState]answer {
		m := map[rollout.RowState]answer{}
		for _, s := range rowStates {
			m[s] = a
		}
		return m
	}
	underWay := map[rollout.RowState]answer{
		rollout.StateQueued: shut, rollout.StateUpdating: once, rollout.StateVerifying: once, rollout.StateDone: open,
		rollout.StateFailed: shut, rollout.StateSkipped: shut, rollout.StateManual: shut,
	}
	want := map[rollout.RunState]map[rollout.RowState]answer{
		rollout.RunServer: every(shut), rollout.RunRunning: underWay, rollout.RunHalted: underWay,
		rollout.RunDone: every(open), rollout.RunEnded: every(open), rollout.RunFailed: every(open),
		rollout.RunSuperseded: every(open),
	}
	for _, run := range runStates {
		for _, row := range rowStates {
			for _, kind := range kinds {
				r.reset(t)
				insert(t, r.s, newRun("run1", run), part(kind, row))
				r.check(t, "run "+string(run)+", row "+string(row), kind, "", want[run][row])
			}
		}
	}
	if len(want) != len(runStates) {
		t.Fatalf("the table has %d run states, want %d", len(want), len(runStates))
	}

	// Only an admin who ended the run releases what was tried under it (D-50).
	for _, run := range runStates {
		r.reset(t)
		insert(t, r.s, newRun("run1", run), part(rollout.KindAgent, rollout.StateSkipped))
		if got := held(t, r.h, "env1", rollout.KindAgent, "").Released; got != (run == rollout.RunEnded) {
			t.Errorf("run %s: released %v", run, got)
		}
	}

	// A part without rows is held in an open run, and only there: another kind, and another environment.
	for _, run := range runStates {
		r.reset(t)
		insert(t, r.s, newRun("run1", run), part(rollout.KindProxy, rollout.StateDone))
		w := open
		if run.Open() {
			w = shut
		}
		r.check(t, "no rows of the kind, run "+string(run), rollout.KindKeepalived, "", w)
		if got := said(held(t, r.h, "env2", rollout.KindProxy, "")); got != w {
			t.Errorf("no rows of the environment, run %s: got %+v, want %+v", run, got, w)
		}
	}

	// A run that failed at the server stage is not the one that answers (D-48).
	later := func(id string, state rollout.RunState) rollout.Run {
		run := newRun(id, state)
		run.CreatedAt = t0.Add(time.Hour)
		return run
	}
	r.reset(t)
	insert(t, r.s, newRun("run1", rollout.RunHalted), part(rollout.KindProxy, rollout.StateUpdating))
	insert(t, r.s, later("run2", rollout.RunFailed))
	r.check(t, "failed in front of halted", rollout.KindProxy, "", once)
	after := part(rollout.KindProxy, rollout.StateSkipped)
	after.Reason = rollout.ReasonAfterFailure
	r.reset(t)
	insert(t, r.s, newRun("run1", rollout.RunDone), after)
	insert(t, r.s, later("run2", rollout.RunFailed))
	r.check(t, "failed in front of done", rollout.KindProxy, "", untilOwn)

	// The newest run that did not fail answers: what an earlier one left is over.
	r.reset(t)
	insert(t, r.s, newRun("run1", rollout.RunDone), after)
	insert(t, r.s, later("run2", rollout.RunDone), part(rollout.KindProxy, rollout.StateDone))
	r.check(t, "the newer finished run", rollout.KindProxy, "", open)

	// Ending a rollout opens everything, a part skipped after a failure too (D-50).
	r.reset(t)
	insert(t, r.s, newRun("run1", rollout.RunEnded), after)
	r.check(t, "ended, skipped after a failure", rollout.KindProxy, "", open)

	// Skipped after a failure, in a run that goes on: held, whatever the other rows of the part say.
	done := part(rollout.KindProxy, rollout.StateDone)
	done.NodeID = "node2"
	for _, run := range []rollout.RunState{rollout.RunRunning, rollout.RunHalted} {
		r.reset(t)
		insert(t, r.s, newRun("run1", run), done, after)
		r.check(t, "done beside skipped after a failure, run "+string(run), rollout.KindProxy, "", shut)
	}

	// An open run whose target is not the version that runs opens nothing by itself (D-06, D-17).
	other := rig{db: r.db, s: r.s, h: rollout.NewHolds(r.db, oldVersion, quiet())}
	for _, run := range runStates {
		for _, row := range rowStates {
			r.reset(t)
			insert(t, r.s, newRun("run1", run), part(rollout.KindProxy, row))
			w := open
			if run.Open() {
				w = shut
			}
			other.check(t, "another version runs, run "+string(run)+", row "+string(row), rollout.KindProxy, "", w)
		}
	}

	// The rows of a part that are not in one state.
	mixed := func(a, b rollout.Row) []rollout.Row {
		a.NodeID, b.NodeID = "node1", "node2"
		return []rollout.Row{a, b}
	}
	p := func(s rollout.RowState) rollout.Row { return part(rollout.KindProxy, s) }
	for _, c := range []struct {
		name string
		rows []rollout.Row
		want answer
	}{
		{"done and queued", mixed(p(rollout.StateDone), p(rollout.StateQueued)), shut},
		{"done and offline", mixed(p(rollout.StateDone), p(rollout.StateSkipped)), open},
		{"done and manual", mixed(p(rollout.StateDone), p(rollout.StateManual)), open},
		{"offline and manual", mixed(p(rollout.StateSkipped), p(rollout.StateManual)), shut},
		{"updating and queued", mixed(p(rollout.StateUpdating), p(rollout.StateQueued)), once},
		{"verifying and done", mixed(p(rollout.StateVerifying), p(rollout.StateDone)), once},
		{"updating and failed", mixed(p(rollout.StateUpdating), p(rollout.StateFailed)), shut},
	} {
		r.reset(t)
		insert(t, r.s, newRun("run1", rollout.RunRunning), c.rows...)
		r.check(t, c.name, rollout.KindProxy, "", c.want)
	}

	// The agents of standalone hosts are parts of their own; a node means nothing to the other kinds.
	r.reset(t)
	a, b := part(rollout.KindAgent, rollout.StateUpdating), part(rollout.KindAgent, rollout.StateQueued)
	b.NodeID = "node2"
	proxy := p(rollout.StateUpdating)
	insert(t, r.s, newRun("run1", rollout.RunRunning), a, b, proxy)
	r.check(t, "the host whose turn it is", rollout.KindAgent, "node1", once)
	r.check(t, "its neighbour", rollout.KindAgent, "node2", shut)
	r.check(t, "a host without a row", rollout.KindAgent, "node3", shut)
	r.check(t, "a proxy asked with another node", rollout.KindProxy, "node9", once)

	// One write of the attempt: with the claim taken the part is held unless the live image is the server's.
	for _, state := range []rollout.RowState{rollout.StateUpdating, rollout.StateVerifying, rollout.StateDone} {
		sent := p(state)
		sent.SentAt = t0
		r.reset(t)
		insert(t, r.s, newRun("run1", rollout.RunRunning), sent)
		w := taken
		if state == rollout.StateDone {
			w = open
		}
		r.check(t, "claimed, "+string(state), rollout.KindProxy, "", w)
	}
	// A claim of an earlier attempt, on a row that is done, does not count for the next one.
	old, next := p(rollout.StateDone), p(rollout.StateUpdating)
	old.SentAt, next.Attempt, next.NodeID = t0, 1, "node2"
	r.reset(t)
	insert(t, r.s, newRun("run1", rollout.RunRunning), old, next)
	r.check(t, "the next attempt", rollout.KindProxy, "", once)

	// A way back that is claimed and has no answer comes before every other row of an open run, and ends with it (D-17).
	back := p(rollout.StateFailed)
	back.RollbackSentAt = t0
	answered := back
	answered.Rollback = rollout.RolledBackDone
	wantBack := map[rollout.RunState]answer{
		rollout.RunServer: goingBack, rollout.RunRunning: goingBack, rollout.RunHalted: goingBack,
		rollout.RunDone: open, rollout.RunEnded: open, rollout.RunSuperseded: open,
	}
	for run, w := range wantBack {
		r.reset(t)
		insert(t, r.s, newRun("run1", run), back)
		r.check(t, "way back claimed, run "+string(run), rollout.KindProxy, "", w)
		if run.Open() {
			other.check(t, "way back claimed, another version runs, run "+string(run), rollout.KindProxy, "", goingBack)
			r.reset(t)
			insert(t, r.s, newRun("run1", run), answered)
			r.check(t, "way back answered, run "+string(run), rollout.KindProxy, "", shut)
		}
	}

	// What a caller makes of a verdict once it knows the live image.
	for _, c := range []struct {
		v            rollout.Verdict
		own, another bool
	}{
		{rollout.Verdict{}, false, false},
		{rollout.Verdict{Held: true}, true, true},
		{rollout.Verdict{Held: true, GoingBack: true}, true, true},
		{rollout.Verdict{Once: true}, false, false},
		{rollout.Verdict{Held: true, UntilCurrent: true}, false, true},
	} {
		if own, another := c.v.HeldFor(true), c.v.HeldFor(false); own != c.own || another != c.another {
			t.Errorf("%+v: HeldFor(own) %v, HeldFor(another) %v; want %v, %v", said(c.v), own, another, c.own, c.another)
		}
	}
}

// TestHeldWhenUnread: what cannot be read is held (D-44), and nothing is claimed.
func TestHeldWhenUnread(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	insert(t, r.s, newRun("run1", rollout.RunRunning), part(rollout.KindProxy, rollout.StateUpdating))
	v := held(t, r.h, "env1", rollout.KindProxy, "")
	if err := r.db.Close(); err != nil {
		t.Fatal(err)
	}
	for _, kind := range kinds {
		got, err := r.h.Held(ctx, "env1", kind, "")
		if err == nil || !got.Held {
			t.Errorf("%s: got %+v, %v; want held with an error", kind, said(got), err)
		}
	}
	if given, err := r.h.Claim(ctx, v, 1); given || err == nil {
		t.Errorf("claim: %v, %v; want refused with an error", given, err)
	}
	if err := r.h.Release(ctx, v); err == nil {
		t.Error("release: no error")
	}
}

// TestHeldUntilByHand: in a finished rollout a part skipped after a failure stays held until a person has updated it, or
// until the server runs another version (D-16, D-17).
func TestHeldUntilByHand(t *testing.T) {
	r := newRig(t)
	for _, kind := range kinds {
		after := part(kind, rollout.StateSkipped)
		after.Reason = rollout.ReasonAfterFailure
		done := part(kind, rollout.StateDone)
		done.NodeID = "node2"
		for _, rows := range [][]rollout.Row{{after}, {done, after}} {
			r.reset(t)
			insert(t, r.s, newRun("run1", rollout.RunDone), rows...)
			v := held(t, r.h, "env1", kind, "")
			if said(v) != untilOwn {
				t.Fatalf("%s: got %+v, want %+v", kind, said(v), untilOwn)
			}
			if !v.HeldFor(false) {
				t.Errorf("%s: open although the live image is not the server's", kind)
			}
			if v.HeldFor(true) {
				t.Errorf("%s: held although the live image is the server's", kind)
			}
			for _, running := range []string{oldVersion, "v0.6.0", ""} {
				h := rollout.NewHolds(r.db, running, quiet())
				if got := said(held(t, h, "env1", kind, "")); got != open {
					t.Errorf("%s, the server runs %q: got %+v, want open", kind, running, got)
				}
			}
		}
	}
}

// claims makes ten claims at once and counts how many are given.
func claims(t *testing.T, claim func() (bool, error)) int {
	t.Helper()
	var (
		wg    sync.WaitGroup
		given atomic.Int64
		start = make(chan struct{})
	)
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ok, err := claim()
			if err != nil {
				t.Error(err)
			}
			if ok {
				given.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	return int(given.Load())
}

func rowsOf(t *testing.T, s *rollout.Store, runID string) []rollout.Row {
	t.Helper()
	rows, err := s.Rows(context.Background(), nil, runID)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// inTx runs one of the store's transitions in a transaction of its own and returns whether it changed anything.
func inTx(s *rollout.Store, f func(*sql.Tx) (bool, error)) (ok bool, err error) {
	err = s.InTx(context.Background(), func(tx *sql.Tx) (err error) {
		ok, err = f(tx)
		return err
	})
	return ok, err
}

func must(t *testing.T, s *rollout.Store, want bool, what string, f func(*sql.Tx) (bool, error)) {
	t.Helper()
	ok, err := inTx(s, f)
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	if ok != want {
		t.Fatalf("%s: changed %v, want %v", what, ok, want)
	}
}

// fixed is a clock that stands still.
type fixed time.Time

func (f fixed) Now() time.Time                     { return time.Time(f) }
func (fixed) After(time.Duration) <-chan time.Time { return nil }

// TestClaimOnce: one write per attempt, held by the database (D-29).
func TestClaimOnce(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	a, b := part(rollout.KindProxy, rollout.StateUpdating), part(rollout.KindProxy, rollout.StateUpdating)
	a.ID, b.ID, b.NodeID = "a", "b", "node2"
	a.ServiceVersion, b.ServiceVersion = 5, 5
	insert(t, r.s, newRun("run1", rollout.RunRunning), a, b)
	r.h.WithClock(fixed(t0.Add(time.Minute)))
	v := held(t, r.h, "env1", rollout.KindProxy, "")
	claim := func(v rollout.Verdict, index uint64) func() (bool, error) {
		return func() (bool, error) { return r.h.Claim(ctx, v, index) }
	}
	if n := claims(t, claim(v, 0)); n != 1 {
		t.Fatalf("%d claims given, want 1", n)
	}
	for _, row := range rowsOf(t, r.s, "run1") {
		if !row.SentAt.Equal(t0.Add(time.Minute)) || row.ServiceVersion != 5 {
			t.Errorf("row %s: sent %v, version index %d; want a claim and the recorded index 5", row.ID, row.SentAt, row.ServiceVersion)
		}
	}

	// A claim given back can be taken again, with the index the write is made at.
	if err := r.h.Release(ctx, held(t, r.h, "env1", rollout.KindProxy, "")); err != nil {
		t.Fatal(err)
	}
	if got := said(held(t, r.h, "env1", rollout.KindProxy, "")); got != once {
		t.Fatalf("after the release: %+v", got)
	}
	if n := claims(t, claim(v, 9)); n != 1 {
		t.Fatalf("after the release: %d claims given, want 1", n)
	}
	for _, row := range rowsOf(t, r.s, "run1") {
		if row.ServiceVersion != 9 {
			t.Errorf("row %s: version index %d, want 9", row.ID, row.ServiceVersion)
		}
	}

	// A failure and Try again: the verdict of the earlier attempt claims nothing.
	moveRow(t, r.s, "a", rollout.StateUpdating, rollout.StateFailed)
	moveRow(t, r.s, "b", rollout.StateUpdating, rollout.StateFailed)
	k := rollout.PartKey{RunID: "run1", EnvID: "env1", Kind: rollout.KindProxy}
	must(t, r.s, true, "requeue", func(tx *sql.Tx) (bool, error) { return r.s.RequeuePart(ctx, tx, k) })
	moveRow(t, r.s, "a", rollout.StateQueued, rollout.StateUpdating)
	moveRow(t, r.s, "b", rollout.StateQueued, rollout.StateUpdating)
	if n := claims(t, claim(v, 0)); n != 0 {
		t.Fatalf("a claim of an earlier attempt was given %d times", n)
	}
	nv := held(t, r.h, "env1", rollout.KindProxy, "")
	if said(nv) != once {
		t.Fatalf("the next attempt: %+v", said(nv))
	}
	if n := claims(t, claim(nv, 0)); n != 1 {
		t.Fatalf("the next attempt: %d claims given, want 1", n)
	}

	// Nothing is claimed for a verdict that is not one to claim, for a part that has failed since, or once the run is over.
	for _, c := range []struct {
		name    string
		between func()
	}{
		{"a row of the part failed", func() { moveRow(t, r.s, "b", rollout.StateUpdating, rollout.StateFailed) }},
		{"the run ended", func() { moveRun(t, r.s, "run1", rollout.RunRunning, rollout.RunEnded) }},
		{"the run superseded", func() { moveRun(t, r.s, "run1", rollout.RunRunning, rollout.RunSuperseded) }},
	} {
		r.reset(t)
		insert(t, r.s, newRun("run1", rollout.RunRunning), a, b)
		v := held(t, r.h, "env1", rollout.KindProxy, "")
		c.between()
		if n := claims(t, claim(v, 0)); n != 0 {
			t.Errorf("%s: %d claims given, want none", c.name, n)
		}
	}
	r.reset(t)
	for _, v := range []rollout.Verdict{held(t, r.h, "env1", rollout.KindProxy, ""), {Held: true}} {
		if n := claims(t, claim(v, 0)); n != 0 {
			t.Errorf("%+v: %d claims given, want none", said(v), n)
		}
	}

	// The claim of one standalone host's agent is not its neighbour's.
	x, y := part(rollout.KindAgent, rollout.StateUpdating), part(rollout.KindAgent, rollout.StateUpdating)
	y.NodeID = "node2"
	insert(t, r.s, newRun("run1", rollout.RunRunning), x, y)
	for _, node := range []string{"node1", "node2"} {
		if n := claims(t, claim(held(t, r.h, "env1", rollout.KindAgent, node), 0)); n != 1 {
			t.Errorf("%s: %d claims given, want 1", node, n)
		}
	}
}

// TestClaimOfAnUnmadeWrite: a claimed write that was not made is made under the claim it has, which is confirmed first: the
// part may have failed since the gate was asked. What is confirmed is seen by a pass that read the row before.
func TestClaimOfAnUnmadeWrite(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	at := t0.Add(time.Minute)
	r.h.WithClock(fixed(at))
	claimed := func() rollout.Verdict {
		r.reset(t)
		row := part(rollout.KindProxy, rollout.StateUpdating)
		row.ID, row.ServiceVersion, row.SentAt = "a", 9, at
		insert(t, r.s, newRun("run1", rollout.RunRunning), row)
		v := held(t, r.h, "env1", rollout.KindProxy, "")
		if !v.Unmade(9) || v.Unmade(10) {
			t.Fatalf("the verdict of a claim at 9 is %+v", v)
		}
		return v
	}
	for name, c := range map[string]struct {
		index   uint64
		between func()
		want    bool
	}{
		"it still stands":         {9, func() {}, true},
		"the service has changed": {10, func() {}, false},
		"the part has failed":     {9, func() { moveRow(t, r.s, "a", rollout.StateUpdating, rollout.StateFailed) }, false},
		"the run has ended":       {9, func() { moveRun(t, r.s, "run1", rollout.RunRunning, rollout.RunEnded) }, false},
	} {
		v := claimed()
		c.between()
		if ok, err := r.h.Claim(ctx, v, c.index); err != nil || ok != c.want {
			t.Errorf("%s: Claim = %v, %v, want %v", name, ok, err, c.want)
		}
		if got := rowsOf(t, r.s, "run1")[0].SentAt.Sub(at); got < 0 || got > time.Microsecond {
			t.Errorf("%s: the claim moved by %v, and with it the part's limit", name, got)
		}
	}

	if ok, err := r.h.Claim(ctx, claimed(), 9); err != nil || !ok {
		t.Fatalf("Claim = %v, %v", ok, err)
	}
	must(t, r.s, false, "a failure decided before the claim was confirmed", func(tx *sql.Tx) (bool, error) {
		return r.s.MoveRow(ctx, tx, "a", rollout.StateUpdating, rollout.RowMove{To: rollout.StateFailed, Reason: rollout.ReasonTimeout, At: at, ClaimedAt: at})
	})
}

// TestPutBackClaimedOnce: one way back per failure, and a new attempt has neither claim (D-29).
func TestPutBackClaimedOnce(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	a, b := part(rollout.KindProxy, rollout.StateFailed), part(rollout.KindProxy, rollout.StateFailed)
	a.ID, b.ID, b.NodeID = "a", "b", "node2"
	a.SentAt, b.SentAt = t0, t0
	ok := part(rollout.KindProxy, rollout.StateDone)
	ok.ID, ok.NodeID, ok.SentAt = "c", "node3", t0
	insert(t, r.s, newRun("run1", rollout.RunHalted), a, b, ok)
	k := rollout.PartKey{RunID: "run1", EnvID: "env1", Kind: rollout.KindProxy}
	claim := func() (bool, error) {
		return inTx(r.s, func(tx *sql.Tx) (bool, error) { return r.s.ClaimPutBack(ctx, tx, k, t0) })
	}
	release := func(tx *sql.Tx) (bool, error) { return r.s.ReleasePutBack(ctx, tx, k) }
	answerIt := func(tx *sql.Tx) (bool, error) { return r.s.AnswerPutBack(ctx, tx, k, rollout.RolledBackNotDone) }

	if n := claims(t, claim); n != 1 {
		t.Fatalf("%d claims given, want 1", n)
	}
	for _, row := range rowsOf(t, r.s, "run1") {
		if claimed := !row.RollbackSentAt.IsZero(); claimed != (row.State == rollout.StateFailed) {
			t.Errorf("row %s in %s: way back claimed %v", row.ID, row.State, claimed)
		}
	}
	// Nothing was sent: the claim goes back and can be taken again.
	must(t, r.s, true, "release", release)
	must(t, r.s, false, "a second release", release)
	if n := claims(t, claim); n != 1 {
		t.Fatalf("after the release: %d claims given, want 1", n)
	}
	// Once answered it is neither given back nor taken again, and the first answer stands.
	must(t, r.s, true, "answer", answerIt)
	must(t, r.s, false, "a second answer", answerIt)
	must(t, r.s, false, "release after the answer", release)
	if n := claims(t, claim); n != 0 {
		t.Fatalf("after the answer: %d claims given, want none", n)
	}

	// Try again empties both claims of the failed rows, and leaves what is done.
	must(t, r.s, true, "requeue", func(tx *sql.Tx) (bool, error) { return r.s.RequeuePart(ctx, tx, k) })
	for _, row := range rowsOf(t, r.s, "run1") {
		if row.ID == "c" {
			if row.State != rollout.StateDone || row.SentAt.IsZero() || row.Attempt != 0 {
				t.Errorf("the done row was changed: %+v", row)
			}
			continue
		}
		if row.State != rollout.StateQueued || row.Attempt != 1 || !row.SentAt.IsZero() || !row.RollbackSentAt.IsZero() ||
			row.Rollback != "" || row.Reason != "" || !row.EndedAt.IsZero() {
			t.Errorf("row %s after Try again: %+v", row.ID, row)
		}
	}
	// No way back without a failure, or in a run that is over or still at the server.
	if n := claims(t, claim); n != 0 {
		t.Fatalf("no failed row: %d claims given", n)
	}
	for _, run := range []rollout.RunState{rollout.RunServer, rollout.RunDone, rollout.RunEnded, rollout.RunSuperseded} {
		r.reset(t)
		insert(t, r.s, newRun("run1", run), a)
		if n := claims(t, claim); n != 0 {
			t.Errorf("run %s: %d claims given, want none", run, n)
		}
	}
}

// TestHeldByHand is the rule for an update of an agent by hand (D-07, D-16): refused until the rollout has reached the
// agent, and never by a rollout that is closed.
func TestHeldByHand(t *testing.T) {
	r := newRig(t)
	refused := func(name, envID, nodeID string, h *rollout.Holds, want bool) {
		t.Helper()
		got, err := h.HeldByHand(context.Background(), envID, nodeID)
		if err != nil || got != want {
			t.Errorf("%s: refused %v, %v; want %v", name, got, err, want)
		}
	}
	// row is a row of one kind, on a node of its own, with the reason its state carries.
	row := func(kind rollout.Kind, state rollout.RowState, node string) rollout.Row {
		p := part(kind, state)
		p.NodeID = node
		return p
	}
	load := func(state rollout.RunState, rows ...rollout.Row) {
		t.Helper()
		r.reset(t)
		insert(t, r.s, newRun("run1", state), rows...)
	}

	refused("without a run", "env1", "", r.h, false)

	// The agent's own row in every state, with the proxies and keepalived through.
	after := map[rollout.RowState]bool{
		rollout.StateQueued: true, rollout.StateUpdating: false, rollout.StateVerifying: false, rollout.StateDone: false,
		rollout.StateFailed: true, rollout.StateSkipped: false, rollout.StateManual: false,
	}
	for _, run := range runStates {
		for _, state := range rowStates {
			load(run, row(rollout.KindProxy, rollout.StateDone, "n1"), row(rollout.KindAgent, state, "a1"))
			want := false
			switch run {
			case rollout.RunServer:
				want = true
			case rollout.RunRunning, rollout.RunHalted:
				want = after[state]
			}
			refused("run "+string(run)+", agent "+string(state), "env1", "", r.h, want)
		}
	}
	skippedAfter := row(rollout.KindAgent, rollout.StateSkipped, "a1")
	skippedAfter.Reason = rollout.ReasonAfterFailure
	load(rollout.RunRunning, skippedAfter)
	refused("skipped after a failure", "env1", "", r.h, false)

	// Stage 2 not finished refuses every agent, whatever its own row says, also from another environment's rows.
	unfinished := []rollout.RowState{rollout.StateQueued, rollout.StateUpdating, rollout.StateVerifying, rollout.StateFailed}
	for _, state := range rowStates {
		for _, kind := range []rollout.Kind{rollout.KindProxy, rollout.KindKeepalived} {
			other := row(kind, state, "n1")
			other.EnvID = "env2"
			for _, run := range []rollout.RunState{rollout.RunRunning, rollout.RunHalted} {
				load(run, other, row(rollout.KindAgent, rollout.StateSkipped, "a1"))
				refused(string(kind)+" "+string(state)+", run "+string(run), "env1", "", r.h, slices.Contains(unfinished, state))
			}
		}
	}

	// A part without rows, once stage 2 is through.
	load(rollout.RunRunning, row(rollout.KindProxy, rollout.StateDone, "n1"))
	refused("no rows of the agents", "env1", "", r.h, false)

	// The agents of standalone hosts are parts of their own; a swarm's are one.
	load(rollout.RunRunning, row(rollout.KindAgent, rollout.StateQueued, "a1"), row(rollout.KindAgent, rollout.StateSkipped, "a2"))
	refused("the host that waits", "env1", "a1", r.h, true)
	refused("its skipped neighbour", "env1", "a2", r.h, false)
	refused("a swarm with a node that waits", "env1", "", r.h, true)
	load(rollout.RunHalted, row(rollout.KindAgent, rollout.StateFailed, "a1"), row(rollout.KindAgent, rollout.StateDone, "a2"))
	refused("a swarm with a failed node", "env1", "", r.h, true)
	refused("the done neighbour of a failed host", "env1", "a2", r.h, false)

	// Another version than the run's target runs: an open run refuses, a closed one does not.
	other := rollout.NewHolds(r.db, oldVersion, quiet())
	for _, run := range runStates {
		load(run, row(rollout.KindAgent, rollout.StateSkipped, "a1"))
		refused("another version runs, run "+string(run), "env1", "", other, run.Open())
	}

	// A run that failed at the server stage is not the one that answers (D-48).
	load(rollout.RunHalted, row(rollout.KindAgent, rollout.StateQueued, "a1"))
	failed := newRun("run2", rollout.RunFailed)
	failed.CreatedAt = t0.Add(time.Hour)
	insert(t, r.s, failed)
	refused("failed in front of halted", "env1", "", r.h, true)

	// What cannot be read refuses (D-44).
	if err := r.db.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := r.h.HeldByHand(context.Background(), "env1", ""); !got || err == nil {
		t.Errorf("unread: refused %v, %v; want refused with an error", got, err)
	}
}
