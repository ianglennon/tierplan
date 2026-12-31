// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// bob takes the actions of these tests; alice started the update.
var bob = By{Actor: audit.Actor{Type: audit.ActorUser, ID: "u-2", Name: "bob"}, IP: "192.0.2.7", UserAgent: "test-agent"}

// actionRig is a machine rig whose store can act: it has the audit log, the clock and a wake that counts.
type actionRig struct {
	*machineRig
	wakes atomic.Int32
}

func newActionRig(t *testing.T) *actionRig {
	t.Helper()
	r := &actionRig{machineRig: newMachineRig(t)}
	r.s.WithAudit(r.options.Audit).WithClock(r.clock).WithWake(func() { r.wakes.Add(1) })
	return r
}

// rowOf is a row of the run "run" as the machine leaves it in state. Its ID is its environment, kind and node.
func rowOf(envID string, kind Kind, node string, state RowState) Row {
	r := Row{
		ID: envID + "-" + string(kind) + "-" + node, RunID: "run", EnvID: envID, EnvName: envID, Kind: kind, NodeID: node,
		NodeName: node, State: state, ToVersion: "v0.5.1",
	}
	if state == StateQueued {
		return r
	}
	r.FromVersion, r.FromImage, r.ToImage = "v0.5.0", "tierplan:v0.5.0", "tierplan:v0.5.1"
	r.ServiceName, r.ServiceVersion, r.StartedAt = "svc", 7, begin
	switch state {
	case StateFailed:
		r.Reason, r.Rollback, r.SentAt, r.RollbackSentAt, r.EndedAt = ReasonNotStarted, RolledBackDone, begin, begin, begin
	case StateDone:
		r.SentAt, r.EndedAt = begin, begin
	case StateSkipped:
		r.Reason, r.EndedAt = ReasonAfterFailure, begin
	case StateManual:
		r.Reason, r.EndedAt = ReasonTooOld, begin
	}
	return r
}

// planned gives the rows their ordinals, in the order they stand in.
func planned(rows ...Row) []Row {
	for i := range rows {
		rows[i].Ordinal = int64(i + 1)
	}
	return rows
}

// shown is what a test compares of a verdict.
type shown struct{ Held, Once, UntilCurrent, GoingBack, Released bool }

var gateHeld = shown{Held: true}

// gate asks the gate of a server on v0.5.1.
func (r *actionRig) gate(t *testing.T, envID string, kind Kind) shown {
	t.Helper()
	v, err := NewHolds(r.db, "v0.5.1", slog.New(slog.DiscardHandler)).Held(testsupport.Context(t), envID, kind, "")
	if err != nil {
		t.Fatal(err)
	}
	return shown{v.Held, v.Once, v.UntilCurrent, v.GoingBack, v.Released}
}

// everything is all that is on record: the runs, their rows and the audit log.
func (r *actionRig) everything(t *testing.T) string {
	t.Helper()
	ctx := testsupport.Context(t)
	var out strings.Builder
	ids, err := r.db.Read.QueryContext(ctx, `SELECT id FROM rollout_runs ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var runs []string
	for ids.Next() {
		var id string
		if err := ids.Scan(&id); err != nil {
			t.Fatal(err)
		}
		runs = append(runs, id)
	}
	if err := errors.Join(ids.Err(), ids.Close()); err != nil {
		t.Fatal(err)
	}
	for _, id := range runs {
		run, _, err := r.s.RunByID(ctx, nil, id)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := r.s.Rows(ctx, nil, id)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&out, "%+v\n%+v\n", run, rows)
	}
	fmt.Fprintf(&out, "%+v\n", r.entries(t))
	return out.String()
}

// add writes another run beside the one of plan.
func (r *actionRig) add(t *testing.T, run Run, rows ...Row) {
	t.Helper()
	ctx := testsupport.Context(t)
	err := r.s.InTx(ctx, func(tx *sql.Tx) error {
		if err := r.s.InsertRun(ctx, tx, run); err != nil {
			return err
		}
		for _, row := range rows {
			row.RunID = run.ID
			if err := r.s.InsertRow(ctx, tx, row); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// byBob checks that e is an entry of bob's action with these words in its details.
func byBob(t *testing.T, e entry, action string, details ...string) {
	t.Helper()
	if e.action != action || e.actorType != string(audit.ActorUser) || e.actorID != "u-2" || e.actorName != "bob" ||
		e.targetType != audit.TargetTypeTierPlan || e.targetID != "v0.5.1" || e.result != string(audit.ResultSuccess) {
		t.Errorf("entry = %+v, want %s by bob for v0.5.1", e, action)
	}
	for _, d := range details {
		if !strings.Contains(e.details, d) {
			t.Errorf("the details of %s do not hold %s: %s", action, d, e.details)
		}
	}
}

// TestRetry: Try again queues the failed rows of one part for a new attempt and lets the run go on once no other failed
// part is left (D-15, D-49).
func TestRetry(t *testing.T) {
	ctx := testsupport.Context(t)
	r := newActionRig(t)
	rows := planned(
		rowOf("env1", KindProxy, "n1", StateDone),
		rowOf("env1", KindProxy, "n2", StateFailed),
		rowOf("env1", KindProxy, "n3", StateFailed),
		rowOf("env1", KindKeepalived, "n1", StateQueued),
		rowOf("env2", KindProxy, "n1", StateFailed),
	)
	r.plan(t, aRun(RunHalted), rows...)
	done, other := r.row(t, "env1-proxy-n1"), r.row(t, "env2-proxy-n1")
	if got := r.gate(t, "env1", KindProxy); got != gateHeld {
		t.Errorf("the failed part before: %+v", got)
	}

	// Any failed row of the part stands for all of it.
	if err := r.s.Retry(ctx, "run", "env1-proxy-n3", bob); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"env1-proxy-n2", "env1-proxy-n3"} {
		got := r.row(t, id)
		if got.State != StateQueued || got.Attempt != 1 || got.Reason != "" || got.Note != "" || got.Rollback != "" ||
			!got.SentAt.IsZero() || !got.RollbackSentAt.IsZero() || !got.StartedAt.IsZero() || !got.EndedAt.IsZero() {
			t.Errorf("%s was not queued anew: %+v", id, got)
		}
		if got.FromVersion != "v0.5.0" || got.FromImage != "tierplan:v0.5.0" {
			t.Errorf("%s lost the record of what it had: %+v", id, got)
		}
	}
	if got := r.row(t, "env1-proxy-n1"); got != done {
		t.Errorf("the done row changed: %+v", got)
	}
	if got := r.row(t, "env2-proxy-n1"); got != other {
		t.Errorf("the other failed part changed: %+v", got)
	}
	if got := r.run(t).State; got != RunHalted {
		t.Errorf("with a failed part undecided the run is %s", got)
	}
	if got := r.gate(t, "env1", KindProxy); got != gateHeld {
		t.Errorf("the queued part in a halted run: %+v", got)
	}

	if err := r.s.Retry(ctx, "run", "env2-proxy-n1", bob); err != nil {
		t.Fatal(err)
	}
	if got := r.run(t).State; got != RunRunning {
		t.Fatalf("with every failed part decided the run is %s", got)
	}
	if got := r.wakes.Load(); got != 2 {
		t.Errorf("wakes = %d, want 2", got)
	}
	entries := r.entries(t)
	if len(entries) != 2 {
		t.Fatalf("entries = %+v, want two", entries)
	}
	byBob(t, entries[0], audit.ActionRolloutRetried, `"environment_id":"env1"`, `"kind":"proxy"`, `"to":"v0.5.1"`, `"update_id":"update"`)
	byBob(t, entries[1], audit.ActionRolloutRetried, `"environment_id":"env2"`)

	// The coordinator opens the part again, and its write can be claimed again.
	r.step(t)
	if got := r.row(t, "env1-proxy-n2").State; got != StateUpdating {
		t.Fatalf("after the pass the row is %s", got)
	}
	if got, want := r.gate(t, "env1", KindProxy), (shown{Once: true}); got != want {
		t.Errorf("the opened part: %+v, want %+v", got, want)
	}
}

// TestSkip: Skip and continue leaves the failed rows as skipped after a failure, which holds them until the next rollout
// or an update by hand (D-15, D-16, D-49).
func TestSkip(t *testing.T) {
	ctx := testsupport.Context(t)
	r := newActionRig(t)
	rows := planned(
		rowOf("env1", KindProxy, "n1", StateDone),
		rowOf("env1", KindProxy, "n2", StateFailed),
		rowOf("env2", KindProxy, "n1", StateFailed),
	)
	r.plan(t, aRun(RunHalted), rows...)
	done, failed := r.row(t, "env1-proxy-n1"), r.row(t, "env1-proxy-n2")
	r.clock.advance(time.Hour)

	if err := r.s.Skip(ctx, "run", "env1-proxy-n2", bob); err != nil {
		t.Fatal(err)
	}
	want := failed
	want.State, want.Reason, want.EndedAt = StateSkipped, ReasonAfterFailure, begin.Add(time.Hour)
	if got := r.row(t, "env1-proxy-n2"); got != want {
		t.Errorf("skipped row:\n got %+v\nwant %+v", got, want)
	}
	if got := r.row(t, "env1-proxy-n1"); got != done {
		t.Errorf("the done row changed: %+v", got)
	}
	if got := r.run(t).State; got != RunHalted {
		t.Errorf("with a failed part undecided the run is %s", got)
	}

	if err := r.s.Skip(ctx, "run", "env2-proxy-n1", bob); err != nil {
		t.Fatal(err)
	}
	if got := r.run(t).State; got != RunRunning {
		t.Fatalf("with every failed part decided the run is %s", got)
	}
	if got := r.gate(t, "env1", KindProxy); got != gateHeld {
		t.Errorf("the skipped part while the run goes on: %+v", got)
	}
	r.step(t)
	if got := r.run(t).State; got != RunDone {
		t.Fatalf("the run is %s, want done", got)
	}
	if got, want := r.gate(t, "env1", KindProxy), (shown{Held: true, UntilCurrent: true}); got != want {
		t.Errorf("the skipped part after the run has finished: %+v, want %+v", got, want)
	}
	if got := r.wakes.Load(); got != 2 {
		t.Errorf("wakes = %d, want 2", got)
	}
	entries := r.entries(t)
	if len(entries) != 3 {
		t.Fatalf("entries = %+v, want two skips and the end", entries)
	}
	byBob(t, entries[0], audit.ActionRolloutSkipped, `"environment_id":"env1"`, `"kind":"proxy"`, `"to":"v0.5.1"`)
	byBob(t, entries[1], audit.ActionRolloutSkipped, `"environment_id":"env2"`)

	// keepalived of an environment whose proxies did not come along goes on only when they answer on the version it needs.
	for _, answers := range []bool{false, true} {
		r.plan(t, aRun(RunHalted), planned(
			rowOf("env1", KindProxy, "n1", StateFailed),
			rowOf("env1", KindKeepalived, "n1", StateQueued),
		)...)
		r.drivers[KindKeepalived].before = func(part) (readiness, error) {
			return readiness{say: sayGo, proxiesAnswer: answers}, nil
		}
		if err := r.s.Skip(ctx, "run", "env1-proxy-n1", bob); err != nil {
			t.Fatal(err)
		}
		r.step(t)
		got := r.row(t, "env1-keepalived-n1")
		if answers && got.State != StateUpdating {
			t.Errorf("keepalived with proxies that answer is %s", got.State)
		}
		if !answers && (got.State != StateSkipped || got.Reason != ReasonAfterFailure) {
			t.Errorf("keepalived with proxies that do not answer is %s %s", got.State, got.Reason)
		}
	}
}

// TestEnd: End closes the whole run under the person's name and opens the gate for everything (D-15, D-50).
func TestEnd(t *testing.T) {
	ctx := testsupport.Context(t)
	r := newActionRig(t)
	rows := planned(
		rowOf("env1", KindProxy, "n1", StateFailed),
		rowOf("env1", KindKeepalived, "n1", StateQueued),
		rowOf("env1", KindAgent, "a1", StateQueued),
		rowOf("env2", KindProxy, "n1", StateSkipped),
		rowOf("env3", KindProxy, "n1", StateDone),
	)
	r.plan(t, aRun(RunHalted), rows...)
	before := r.rows(t)
	parts := []PartKey{
		{EnvID: "env1", Kind: KindProxy}, {EnvID: "env1", Kind: KindKeepalived}, {EnvID: "env1", Kind: KindAgent},
		{EnvID: "env2", Kind: KindProxy}, {EnvID: "env3", Kind: KindProxy},
	}
	if got := r.gate(t, "env2", KindProxy); got != gateHeld {
		t.Errorf("the skipped part before: %+v", got)
	}
	r.clock.advance(time.Hour)

	if err := r.s.End(ctx, "run", bob); err != nil {
		t.Fatal(err)
	}
	run := r.run(t)
	if run.State != RunEnded || run.EndedBy != "bob" || !run.EndedAt.Equal(begin.Add(time.Hour)) {
		t.Errorf("run = %+v, want ended by bob", run)
	}
	if got := r.rows(t); !slices.Equal(got, before) {
		t.Errorf("rows changed:\n got %+v\nwant %+v", got, before)
	}
	for _, p := range parts {
		if got, want := r.gate(t, p.EnvID, p.Kind), (shown{Released: true}); got != want {
			t.Errorf("%s: %+v, want open", label(p), got)
		}
	}
	if got := r.wakes.Load(); got != 1 {
		t.Errorf("wakes = %d, want 1", got)
	}
	entries := r.entries(t)
	if len(entries) != 1 {
		t.Fatalf("entries = %+v, want one", entries)
	}
	byBob(t, entries[0], audit.ActionRolloutEnded, `"from":"v0.5.0"`, `"to":"v0.5.1"`, `"update_id":"update"`)
}

// movedOn checks that each call is refused as too late and that nothing at all was written.
func movedOn(t *testing.T, r *actionRig, calls map[string]func() error) {
	t.Helper()
	before, wakes := r.everything(t), r.wakes.Load()
	for name, call := range calls {
		if err := call(); !errors.Is(err, ErrMovedOn) {
			t.Errorf("%s: %v, want ErrMovedOn", name, err)
		}
	}
	if after := r.everything(t); after != before {
		t.Errorf("something was written:\n%s\nbefore:\n%s", after, before)
	}
	if got := r.wakes.Load(); got != wakes {
		t.Errorf("the coordinator was woken for nothing")
	}
}

// TestActionsAreBoundToTheirMoment: an action names its run and a row of its part; one that comes late, for another run
// or for a part that is decided already, changes nothing and says so (D-15, T-54-38).
func TestActionsAreBoundToTheirMoment(t *testing.T) {
	ctx := testsupport.Context(t)
	r := newActionRig(t)
	r.plan(t, aRun(RunHalted), planned(
		rowOf("env1", KindProxy, "n1", StateDone),
		rowOf("env1", KindProxy, "n2", StateFailed),
		rowOf("env1", KindAgent, "a1", StateQueued),
	)...)
	earlier := aRun(RunSuperseded)
	earlier.ID, earlier.UpdateID = "earlier", "update-0"
	old := rowOf("env1", KindProxy, "n2", StateFailed)
	old.ID, old.Ordinal = "old-row", 1
	r.add(t, earlier, old)

	calls := map[string]func() error{
		"end of no run":     func() error { return r.s.End(ctx, "no-run", bob) },
		"end of an old run": func() error { return r.s.End(ctx, "earlier", bob) },
	}
	for name, ids := range map[string][2]string{
		"no run":            {"no-run", "env1-proxy-n2"},
		"an old run":        {"earlier", "old-row"},
		"a row of another":  {"run", "old-row"},
		"no row":            {"run", "no-row"},
		"a done row":        {"run", "env1-proxy-n1"},
		"a queued row":      {"run", "env1-agent-a1"},
		"no row and no run": {"", ""},
	} {
		calls["retry of "+name] = func() error { return r.s.Retry(ctx, ids[0], ids[1], bob) }
		calls["skip of "+name] = func() error { return r.s.Skip(ctx, ids[0], ids[1], bob) }
	}
	movedOn(t, r, calls)

	for _, state := range []RunState{RunServer, RunRunning, RunDone, RunEnded, RunFailed, RunSuperseded} {
		r.plan(t, aRun(state), planned(rowOf("env1", KindProxy, "n1", StateFailed))...)
		movedOn(t, r, map[string]func() error{
			"retry, run " + string(state): func() error { return r.s.Retry(ctx, "run", "env1-proxy-n1", bob) },
			"skip, run " + string(state):  func() error { return r.s.Skip(ctx, "run", "env1-proxy-n1", bob) },
			"end, run " + string(state):   func() error { return r.s.End(ctx, "run", bob) },
		})
	}

	retry := func() error { return r.s.Retry(ctx, "run", "env1-proxy-n1", bob) }
	skip := func() error { return r.s.Skip(ctx, "run", "env1-proxy-n1", bob) }
	end := func() error { return r.s.End(ctx, "run", bob) }
	for name, pair := range map[string][]func() error{
		"retry": {retry}, "skip": {skip}, "end": {end}, "all three": {retry, skip, end},
	} {
		r.plan(t, aRun(RunHalted), planned(rowOf("env1", KindProxy, "n1", StateFailed))...)
		wakes := r.wakes.Load()
		var (
			wg    sync.WaitGroup
			won   atomic.Int32
			start = make(chan struct{})
		)
		for i := range 12 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				switch err := pair[i%len(pair)](); {
				case err == nil:
					won.Add(1)
				case !errors.Is(err, ErrMovedOn):
					t.Errorf("%s at once: %v", name, err)
				}
			}()
		}
		close(start)
		wg.Wait()
		if got := won.Load(); got != 1 {
			t.Errorf("%s at once: %d won, want 1", name, got)
		}
		if got := len(r.entries(t)); got != 1 {
			t.Errorf("%s at once: %d entries, want 1", name, got)
		}
		if got := r.wakes.Load() - wakes; got != 1 {
			t.Errorf("%s at once: %d wakes, want 1", name, got)
		}
	}

	// Without an audit log nothing is done.
	r.plan(t, aRun(RunHalted), planned(rowOf("env1", KindProxy, "n1", StateFailed))...)
	before := r.everything(t)
	bare := NewStore(r.db)
	for name, err := range map[string]error{
		"retry": bare.Retry(ctx, "run", "env1-proxy-n1", bob),
		"skip":  bare.Skip(ctx, "run", "env1-proxy-n1", bob),
		"end":   bare.End(ctx, "run", bob),
	} {
		if err == nil || errors.Is(err, ErrMovedOn) {
			t.Errorf("%s without an audit log: %v", name, err)
		}
	}
	if after := r.everything(t); after != before {
		t.Errorf("written without an audit log:\n%s", after)
	}
}

// TestDismiss: only a finished or ended run that is the one a page shows can be dismissed, and the entry that it is given
// is written with it or not at all.
func TestDismiss(t *testing.T) {
	ctx := testsupport.Context(t)
	r := newActionRig(t)
	seen := audit.Entry{
		Actor: bob.Actor, Action: audit.ActionWarningAcknowledged, TargetType: audit.TargetTypeTierPlan, TargetID: "v0.5.1",
		Result: audit.ResultSuccess, IP: bob.IP, UserAgent: bob.UserAgent,
	}
	for _, state := range []RunState{RunDone, RunEnded} {
		r.plan(t, aRun(state))
		r.clock.advance(time.Minute)
		when := r.clock.Now()
		if err := r.s.Dismiss(ctx, "run", seen); err != nil {
			t.Fatalf("dismiss of a %s run: %v", state, err)
		}
		if got := r.run(t); !got.DismissedAt.Equal(when) || got.State != state {
			t.Errorf("run = %+v, want dismissed at %v", got, when)
		}
		// Another admin's page asks again: no error, the first time stands, and it is on record that they did.
		r.clock.advance(time.Minute)
		if err := r.s.Dismiss(ctx, "run", seen); err != nil {
			t.Fatalf("dismiss again: %v", err)
		}
		if got := r.run(t); !got.DismissedAt.Equal(when) {
			t.Errorf("dismissed at %v, want %v", got.DismissedAt, when)
		}
		if got := r.actions(t); !slices.Equal(got, []string{audit.ActionWarningAcknowledged, audit.ActionWarningAcknowledged}) {
			t.Errorf("actions = %v", got)
		}
		byBob(t, r.entries(t)[0], audit.ActionWarningAcknowledged)
	}

	for _, state := range []RunState{RunServer, RunRunning, RunHalted, RunFailed, RunSuperseded} {
		r.plan(t, aRun(state))
		movedOn(t, r, map[string]func() error{"a run " + string(state): func() error { return r.s.Dismiss(ctx, "run", seen) }})
	}
	r.plan(t, aRun(RunDone))
	newer := aRun(RunFailed)
	newer.ID, newer.UpdateID, newer.CreatedAt = "newer", "update-2", begin.Add(time.Hour)
	r.add(t, newer)
	movedOn(t, r, map[string]func() error{
		"a run that is not the one shown": func() error { return r.s.Dismiss(ctx, "run", seen) },
		"no run":                          func() error { return r.s.Dismiss(ctx, "no-run", seen) },
	})

	// A later run that failed at the server stage opened this one again (D-48). It then stops last, so it is the one shown.
	r.plan(t, aRun(RunHalted))
	move := func(id string, from, to RunState, by string) {
		t.Helper()
		r.clock.advance(time.Minute)
		err := r.s.InTx(ctx, func(tx *sql.Tx) error {
			ok, err := r.s.MoveRun(ctx, tx, id, from, RunMove{To: to, At: r.clock.Now(), SupersededBy: by})
			if err == nil && !ok {
				t.Errorf("run %s was not %s", id, from)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	shown := func(when, id string) {
		t.Helper()
		if v, err := r.s.Current(ctx); err != nil || v == nil || v.Run.ID != id {
			t.Errorf("%s: %+v, %v is shown, want %s", when, v, err, id)
		}
	}
	move("run", RunHalted, RunSuperseded, "newer")
	newer = aRun(RunServer)
	newer.ID, newer.UpdateID, newer.CreatedAt = "newer", "update-2", begin.Add(time.Hour)
	r.add(t, newer)
	move("newer", RunServer, RunFailed, "")
	shown("after the later update failed", "newer")
	move("run", RunSuperseded, RunHalted, "")
	move("run", RunHalted, RunRunning, "")
	move("run", RunRunning, RunDone, "")
	shown("after the older update finished", "run")
	if err := r.s.Dismiss(ctx, "run", seen); err != nil {
		t.Errorf("dismiss an older run that finished last: %v", err)
	}

	// Both or neither.
	r.plan(t, aRun(RunDone))
	refused := seen
	refused.Details = map[string]string{"password": "x"}
	for name, err := range map[string]error{
		"an entry that is refused": r.s.Dismiss(ctx, "run", refused),
		"no audit log":             NewStore(r.db).Dismiss(ctx, "run", seen),
	} {
		if err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if got := r.run(t); !got.DismissedAt.IsZero() {
		t.Errorf("dismissed without its entry: %+v", got)
	}
	if got := r.actions(t); len(got) != 0 {
		t.Errorf("actions = %v, want none", got)
	}
	if got := r.wakes.Load(); got != 0 {
		t.Errorf("wakes = %d, want none for a dismissal", got)
	}
}

// TestActionsTakeIDsOnly: an action never takes an image, a version or a host from its caller.
func TestActionsTakeIDsOnly(t *testing.T) {
	ctxType := reflect.TypeFor[context.Context]()
	text, by := reflect.TypeFor[string](), reflect.TypeFor[By]()
	for name, want := range map[string][]reflect.Type{
		"Retry":   {ctxType, text, text, by},
		"Skip":    {ctxType, text, text, by},
		"End":     {ctxType, text, by},
		"Dismiss": {ctxType, text, reflect.TypeFor[audit.Entry]()},
	} {
		m, ok := reflect.TypeFor[*Store]().MethodByName(name)
		if !ok {
			t.Errorf("no method %s", name)
			continue
		}
		var got []reflect.Type
		for i := 1; i < m.Type.NumIn(); i++ { // the first is the store
			got = append(got, m.Type.In(i))
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s takes %v, want %v", name, got, want)
		}
	}
	var fields []string
	for i := range by.NumField() {
		fields = append(fields, by.Field(i).Name+" "+by.Field(i).Type.String())
	}
	if want := []string{"Actor audit.Actor", "IP string", "UserAgent string"}; !slices.Equal(fields, want) {
		t.Errorf("By holds %v, want %v", fields, want)
	}
}
