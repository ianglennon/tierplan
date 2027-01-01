// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// nextUpdate is bob's update from v0.5.1, the target of aRun, to v0.5.2.
func nextUpdate(rows ...Row) Start {
	return Start{
		UpdateID: "update-2", JobID: "job-2", Actor: selfupdatewire.Actor{ID: "u-2", Name: "bob"},
		From: "v0.5.1", To: "v0.5.2", Rows: rows,
	}
}

// begin records st as the server's update does, in a transaction of its caller.
func (r *actionRig) begin(t *testing.T, st Start) error {
	t.Helper()
	ctx := testsupport.Context(t)
	return r.s.InTx(ctx, func(tx *sql.Tx) error { return r.s.Begin(ctx, tx, st) })
}

// serverEnded tells the end of the server stage as the outcome of the update does.
func (r *actionRig) serverEnded(t *testing.T, updateID string, outcome selfupdatewire.Outcome) {
	t.Helper()
	ctx := testsupport.Context(t)
	err := r.s.InTx(ctx, func(tx *sql.Tx) error { return r.s.ServerEnded(ctx, tx, updateID, outcome, r.clock.Now()) })
	if err != nil {
		t.Fatalf("ServerEnded(%s, %s): %v", updateID, outcome, err)
	}
}

func (r *actionRig) byUpdate(t *testing.T, updateID string) Run {
	t.Helper()
	run, found, err := r.s.RunByUpdate(testsupport.Context(t), nil, updateID)
	if err != nil || !found {
		t.Fatalf("read the run of %s: %v, %v", updateID, found, err)
	}
	return run
}

// entryIs checks who did what to which version.
func entryIs(t *testing.T, e entry, action, actorID, version string) {
	t.Helper()
	wantType := audit.ActorUser
	if actorID == "" {
		actorID, wantType = audit.SystemUpdate.ID, audit.SystemUpdate.Type
	}
	if e.action != action || e.actorType != string(wantType) || e.actorID != actorID || e.targetType != audit.TargetTypeTierPlan ||
		e.targetID != version {
		t.Errorf("entry = %+v, want %s by %s for %s", e, action, actorID, version)
	}
}

// TestBegin: the run and its rows are written in the transaction that records the server's update, and a halted run makes
// way for it (D-27, D-45).
func TestBegin(t *testing.T) {
	ctx := testsupport.Context(t)
	r := newActionRig(t)
	given := []Row{
		{
			EnvID: "env2", EnvName: "two", Kind: KindProxy, NodeID: "n1", NodeName: "n1", ServiceName: "svc",
			FromVersion: "v0.5.1", FromImage: "tierplan:v0.5.1", FromDigest: "sha256:aa", ToVersion: "v0.5.2", ToImage: "tierplan:v0.5.2",
			// What only the new release knows, and what no new row has.
			ToDigest: "sha256:bb", Scanner: "sha256:cc", Attempt: 3, SentAt: begin, RollbackSentAt: begin,
			Rollback: RolledBackDone, Note: NoteRollingBack, StartedAt: begin, EndedAt: begin,
		},
		{EnvID: "env1", EnvName: "one", Kind: KindAgent, NodeID: "a1", State: StateSkipped, Reason: ReasonOffline},
		{EnvID: "env1", EnvName: "one", Kind: KindAgent, NodeID: "a2", State: StateManual, Reason: ReasonTooOld},
	}
	start := nextUpdate(slices.Clone(given)...)

	// Alone.
	if err := r.begin(t, start); err != nil {
		t.Fatal(err)
	}
	run := r.byUpdate(t, "update-2")
	want := Run{
		ID: run.ID, UpdateID: "update-2", JobID: "job-2", ActorID: "u-2", ActorName: "bob", FromVersion: "v0.5.1",
		ToVersion: "v0.5.2", State: RunServer, CreatedAt: begin, UpdatedAt: begin,
	}
	if run.ID == "" || run != want {
		t.Errorf("run:\n got %+v\nwant %+v", run, want)
	}
	rows, err := r.s.Rows(ctx, nil, run.ID)
	if err != nil || len(rows) != 3 {
		t.Fatalf("rows = %d, %v; want 3", len(rows), err)
	}
	ids := map[string]bool{}
	for i, got := range rows {
		w := given[i]
		w.ID, w.RunID, w.Ordinal = got.ID, run.ID, int64(i+1)
		if i == 0 {
			w.State, w.ToDigest, w.Scanner, w.Attempt, w.Rollback, w.Note = StateQueued, "", "", 0, "", ""
			w.SentAt, w.RollbackSentAt, w.StartedAt, w.EndedAt = time.Time{}, time.Time{}, time.Time{}, time.Time{}
		}
		if got != w {
			t.Errorf("row %d:\n got %+v\nwant %+v", i, got, w)
		}
		ids[got.ID] = got.ID != ""
	}
	if len(ids) != 3 || ids[""] {
		t.Errorf("the rows have no IDs of their own: %v", ids)
	}
	if !slices.Equal(start.Rows, given) {
		t.Errorf("the caller's rows were changed")
	}
	v, err := NewHolds(r.db, "v0.5.1", slog.New(slog.DiscardHandler)).Held(ctx, "env2", KindProxy, "")
	if err != nil || !v.Held {
		t.Errorf("at the server stage the proxy is not held: %+v, %v", v, err)
	}
	if got := r.actions(t); len(got) != 0 {
		t.Errorf("actions = %v, want none before the server stage has ended", got)
	}

	// Over a halted run.
	r.plan(t, aRun(RunHalted), planned(rowOf("env1", KindProxy, "n1", StateFailed))...)
	before := r.rows(t)
	if err := r.begin(t, nextUpdate()); err != nil {
		t.Fatal(err)
	}
	old, next := r.run(t), r.byUpdate(t, "update-2")
	if old.State != RunSuperseded || old.SupersededBy != next.ID || next.State != RunServer || !old.EndedAt.Equal(begin) {
		t.Errorf("old = %+v, new = %+v", old, next)
	}
	if got := r.rows(t); !slices.Equal(got, before) {
		t.Errorf("the rows of the closed run changed: %+v", got)
	}
	entries := r.entries(t)
	if len(entries) != 1 {
		t.Fatalf("entries = %+v, want one", entries)
	}
	entryIs(t, entries[0], audit.ActionRolloutSuperseded, "u-2", "v0.5.1")

	// A finished run is left alone.
	r.plan(t, aRun(RunDone))
	done := r.run(t)
	if err := r.begin(t, nextUpdate()); err != nil {
		t.Fatal(err)
	}
	if got := r.run(t); got != done {
		t.Errorf("the finished run changed: %+v", got)
	}

	// Not while one is running.
	for _, state := range []RunState{RunServer, RunRunning} {
		r.plan(t, aRun(state), planned(rowOf("env1", KindProxy, "n1", StateQueued))...)
		was := r.everything(t)
		if err := r.begin(t, nextUpdate(given...)); !errors.Is(err, ErrRunning) {
			t.Errorf("over a run in %s: %v, want ErrRunning", state, err)
		}
		if got := r.everything(t); got != was {
			t.Errorf("over a run in %s something was written:\n%s", state, got)
		}
	}

	// A transaction of the caller that fails leaves all as it was.
	r.plan(t, aRun(RunHalted), planned(rowOf("env1", KindProxy, "n1", StateFailed))...)
	was, no := r.everything(t), errors.New("the update is not recorded")
	err = r.s.InTx(ctx, func(tx *sql.Tx) error {
		if err := r.s.Begin(ctx, tx, nextUpdate(given...)); err != nil {
			return err
		}
		return no
	})
	if !errors.Is(err, no) {
		t.Fatal(err)
	}
	if got := r.everything(t); got != was {
		t.Errorf("a rolled-back start left a trace:\n%s", got)
	}

	// Nor does a start that cannot be recorded: without an audit log the halted run is not closed.
	bare := NewStore(r.db)
	if err := bare.InTx(ctx, func(tx *sql.Tx) error { return bare.Begin(ctx, tx, nextUpdate()) }); err == nil {
		t.Error("a halted run was closed without an entry")
	}
	if got := r.everything(t); got != was {
		t.Errorf("without an audit log something was written:\n%s", got)
	}
}

// answers is what the gate says of every part of the fleet below, to a loop and to an update by hand.
func (r *actionRig) answers(t *testing.T) []string {
	t.Helper()
	ctx := testsupport.Context(t)
	var out []string
	for _, env := range []string{"env1", "env2", "env3"} {
		for _, kind := range []Kind{KindProxy, KindKeepalived, KindAgent} {
			out = append(out, fmt.Sprintf("%s %s %+v", env, kind, r.gate(t, env, kind)))
		}
		refused, err := NewHolds(r.db, "v0.5.1", slog.New(slog.DiscardHandler)).HeldByHand(ctx, env, "")
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s by hand %v", env, refused))
	}
	return out
}

// stopped are the rows of a run that halted with one part failed, one done, one skipped after a failure and one waiting.
func stopped() []Row {
	return planned(
		rowOf("env1", KindProxy, "n1", StateFailed),
		rowOf("env1", KindAgent, "a1", StateQueued),
		rowOf("env2", KindProxy, "n1", StateDone),
		rowOf("env2", KindKeepalived, "n1", StateSkipped),
	)
}

// TestServerEnded: the end of the server stage starts the rollout, or takes it back without changing what is held (D-27,
// D-48).
func TestServerEnded(t *testing.T) {
	r := newActionRig(t)

	// Updated: running, with one start on record, also when no row is queued, and the next pass finishes such a run.
	for name, rows := range map[string][]Row{
		"with a queued row": {{EnvID: "env1", Kind: KindProxy, NodeID: "n1"}},
		"with no rows":      nil,
	} {
		r.plan(t, aRun(RunDone))
		if err := r.begin(t, nextUpdate(rows...)); err != nil {
			t.Fatal(err)
		}
		r.clock.advance(time.Minute)
		r.serverEnded(t, "update-2", selfupdatewire.OutcomeUpdated)
		run := r.byUpdate(t, "update-2")
		if run.State != RunRunning || !run.StartedAt.Equal(r.clock.Now()) {
			t.Errorf("%s: run = %+v, want running since now", name, run)
		}
		entries := r.entries(t)
		if len(entries) != 1 {
			t.Fatalf("%s: entries = %+v, want one", name, entries)
		}
		entryIs(t, entries[0], audit.ActionRolloutStarted, "u-2", "v0.5.2")
		if rows == nil {
			r.step(t)
			if got := r.byUpdate(t, "update-2").State; got != RunDone {
				t.Errorf("%s: after a pass the run is %s, want done", name, got)
			}
		}
	}

	// Rolled back, failed, withdrawn (told as failed) or a word of another version: the run failed, and the halted one that
	// it had closed is halted again. The gate says of every part what it said before the start.
	for _, outcome := range []selfupdatewire.Outcome{selfupdatewire.OutcomeRolledBack, selfupdatewire.OutcomeFailed, "something_new"} {
		halted := aRun(RunHalted)
		halted.StartedAt, halted.HaltedAt = begin, begin
		r.plan(t, halted, stopped()...)
		before, rows := r.answers(t), r.rows(t)
		if err := r.begin(t, nextUpdate(Row{EnvID: "env1", Kind: KindProxy, NodeID: "n1"})); err != nil {
			t.Fatal(err)
		}
		if got := r.answers(t); slices.Equal(got, before) {
			t.Fatalf("the start changed no answer, so the test says nothing: %v", got)
		}
		r.clock.advance(time.Minute)
		r.serverEnded(t, "update-2", outcome)

		if got := r.byUpdate(t, "update-2"); got.State != RunFailed || !got.EndedAt.Equal(r.clock.Now()) {
			t.Errorf("%s: the new run = %+v, want failed", outcome, got)
		}
		old := r.run(t)
		if old.State != RunHalted || old.SupersededBy != "" || !old.EndedAt.IsZero() || !old.HaltedAt.Equal(begin) {
			t.Errorf("%s: the closed run = %+v, want halted again since its first halt", outcome, old)
		}
		if got := r.answers(t); !slices.Equal(got, before) {
			t.Errorf("%s: the gate:\n got %v\nwant %v", outcome, got, before)
		}
		if got := r.rows(t); !slices.Equal(got, rows) {
			t.Errorf("%s: rows = %+v", outcome, got)
		}
		entries := r.entries(t)
		if len(entries) != 2 {
			t.Fatalf("%s: entries = %+v, want superseded and reopened", outcome, entries)
		}
		entryIs(t, entries[1], audit.ActionRolloutReopened, "", "v0.5.1")
		if err := r.s.Retry(testsupport.Context(t), "run", "env1-proxy-n1", bob); err != nil {
			t.Errorf("%s: the reopened run cannot be tried again: %v", outcome, err)
		}
	}

	// A finished run is not closed by a start, and a failed update leaves what it holds.
	r.plan(t, aRun(RunDone), stopped()...)
	before := r.answers(t)
	if err := r.begin(t, nextUpdate()); err != nil {
		t.Fatal(err)
	}
	r.serverEnded(t, "update-2", selfupdatewire.OutcomeRolledBack)
	if got := r.answers(t); !slices.Equal(got, before) {
		t.Errorf("after a failed update over a finished run:\n got %v\nwant %v", got, before)
	}
	if got := r.actions(t); len(got) != 0 {
		t.Errorf("actions = %v, want none", got)
	}
}

// TestServerEndedTwice: one update can have two outcomes, and settling twice never changes a run twice.
func TestServerEndedTwice(t *testing.T) {
	r := newActionRig(t)
	for name, outcomes := range map[string][]selfupdatewire.Outcome{
		"rolled back, then failed": {selfupdatewire.OutcomeRolledBack, selfupdatewire.OutcomeFailed},
		"updated twice":            {selfupdatewire.OutcomeUpdated, selfupdatewire.OutcomeUpdated},
		"updated, then failed":     {selfupdatewire.OutcomeUpdated, selfupdatewire.OutcomeFailed},
	} {
		r.plan(t, aRun(RunHalted), stopped()...)
		if err := r.begin(t, nextUpdate()); err != nil {
			t.Fatal(err)
		}
		r.serverEnded(t, "update-2", outcomes[0])
		once := r.everything(t)
		r.clock.advance(time.Minute)
		r.serverEnded(t, "update-2", outcomes[1])
		if got := r.everything(t); got != once {
			t.Errorf("%s: the second outcome changed something:\n got %s\nwant %s", name, got, once)
		}
	}

	r.plan(t, aRun(RunHalted), stopped()...)
	was := r.everything(t)
	r.serverEnded(t, "an-update-without-a-run", selfupdatewire.OutcomeRolledBack)
	if got := r.everything(t); got != was {
		t.Errorf("an update without a run changed something:\n%s", got)
	}
}

// TestSettle: what a start finds. The running version decides about an open run (D-17).
func TestSettle(t *testing.T) {
	ctx := testsupport.Context(t)
	r := newActionRig(t)
	settle := func(t *testing.T, version string) {
		t.Helper()
		if err := r.s.Settle(ctx, version, false); err != nil {
			t.Fatalf("Settle(%s): %v", version, err)
		}
		// A second start on the same version writes nothing more.
		was := r.everything(t)
		r.clock.advance(time.Minute)
		if err := r.s.Settle(ctx, version, false); err != nil {
			t.Fatal(err)
		}
		if got := r.everything(t); got != was {
			t.Errorf("a second Settle(%s) changed something:\n got %s\nwant %s", version, got, was)
		}
	}
	// aRun is the update from v0.5.0 to v0.5.1.
	for _, c := range []struct {
		from            RunState
		running         string
		want            RunState
		action, actorID string
	}{
		{RunServer, "v0.5.1", RunRunning, audit.ActionRolloutStarted, "u-1"},
		{RunServer, "v0.5.0", RunFailed, "", ""},
		{RunServer, "v0.6.0", RunSuperseded, audit.ActionRolloutSuperseded, ""},
		{RunServer, "dev", RunSuperseded, audit.ActionRolloutSuperseded, ""},
		{RunRunning, "v0.5.1", RunRunning, "", ""},
		{RunRunning, "v0.5.0", RunSuperseded, audit.ActionRolloutSuperseded, ""},
		{RunRunning, "v0.6.0", RunSuperseded, audit.ActionRolloutSuperseded, ""},
		{RunHalted, "v0.5.1", RunHalted, "", ""},
		{RunHalted, "v0.5.0", RunSuperseded, audit.ActionRolloutSuperseded, ""},
		{RunHalted, "v0.6.0", RunSuperseded, audit.ActionRolloutSuperseded, ""},
		{RunDone, "v0.6.0", RunDone, "", ""},
		{RunEnded, "v0.6.0", RunEnded, "", ""},
		{RunFailed, "v0.6.0", RunFailed, "", ""},
		{RunSuperseded, "v0.6.0", RunSuperseded, "", ""},
	} {
		name := string(c.from) + " on " + c.running
		r.plan(t, aRun(c.from), stopped()...)
		rows := r.rows(t)
		settle(t, c.running)
		if got := r.run(t); got.State != c.want || got.SupersededBy != "" {
			t.Errorf("%s: run = %+v, want %s", name, got, c.want)
		}
		if got := r.rows(t); !slices.Equal(got, rows) {
			t.Errorf("%s: rows = %+v", name, got)
		}
		switch entries := r.entries(t); {
		case c.action == "" && len(entries) != 0, c.action != "" && len(entries) != 1:
			t.Errorf("%s: entries = %+v, want %q", name, entries, c.action)
		case c.action != "":
			entryIs(t, entries[0], c.action, c.actorID, "v0.5.1")
		}
		if c.want == RunSuperseded && c.from.Open() {
			// No hold may survive an update by hand.
			v, err := NewHolds(r.db, c.running, slog.New(slog.DiscardHandler)).Held(ctx, "env1", KindProxy, "")
			if err != nil || v.Held {
				t.Errorf("%s: the gate = %+v, %v; want open", name, v, err)
			}
		}
	}

	// The starting version runs although no outcome was told: as for a failed one, the halted run that the start had
	// closed is halted again.
	r.plan(t, aRun(RunHalted), stopped()...)
	before := r.answers(t)
	if err := r.begin(t, nextUpdate()); err != nil {
		t.Fatal(err)
	}
	settle(t, "v0.5.1")
	if got := r.byUpdate(t, "update-2").State; got != RunFailed {
		t.Errorf("the new run is %s, want failed", got)
	}
	if got := r.run(t); got.State != RunHalted || got.SupersededBy != "" {
		t.Errorf("the closed run = %+v, want halted again", got)
	}
	if got := r.answers(t); !slices.Equal(got, before) {
		t.Errorf("the gate:\n got %v\nwant %v", got, before)
	}
	if got := r.actions(t); !slices.Equal(got, []string{audit.ActionRolloutSuperseded, audit.ActionRolloutReopened}) {
		t.Errorf("actions = %v", got)
	}

	// No rollout at all.
	if _, err := r.db.Write.Exec(`DELETE FROM rollout_runs`); err != nil {
		t.Fatal(err)
	}
	if err := r.s.Settle(ctx, "v0.5.1", false); err != nil {
		t.Errorf("without a run: %v", err)
	}
}

// TestSettleUnfinished: while the outcome of the server's update could not be read or told, a run at the server stage
// waits for it, whatever runs.
func TestSettleUnfinished(t *testing.T) {
	r := newActionRig(t)
	ctx := context.Background()
	r.plan(t, aRun(RunHalted), stopped()...)
	if err := r.begin(t, nextUpdate()); err != nil {
		t.Fatal(err)
	}
	was := r.everything(t)
	for _, running := range []string{"v0.5.2", "v0.5.1", "v0.6.0"} {
		if err := r.s.Settle(ctx, running, true); err != nil {
			t.Fatal(err)
		}
		if got := r.everything(t); got != was {
			t.Errorf("on %s with an unfinished update something changed:\n%s", running, got)
		}
	}
	// The outcome is told later, and settles it then.
	r.serverEnded(t, "update-2", selfupdatewire.OutcomeUpdated)
	if got := r.byUpdate(t, "update-2").State; got != RunRunning {
		t.Errorf("the run is %s", got)
	}
}
