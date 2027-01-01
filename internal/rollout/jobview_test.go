// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The job of a rollout, on a real database: it follows the run and its rows, and nothing goes by it.

// admin is who decides about a halted rollout.
var admin = By{Actor: audit.Actor{Type: audit.ActorUser, ID: "u-1", Name: "alice"}}

// jobRows are the parts of the rollouts below: the proxies of two environments, one of two nodes, and an agent that the
// start of the update found it cannot update.
func jobRows() []Row {
	rows := fleet(site{id: "a", name: "alpha", proxies: []string{"n1", "n2"}}, site{id: "b", name: "beta", proxies: []string{"n3"}})
	return append(rows, Row{
		EnvID: "c", EnvName: "gamma", Kind: KindAgent, NodeID: "c1", NodeName: "c1", State: StateManual,
		Reason: ReasonTooOld, ToVersion: "v0.5.1",
	})
}

// begun is a rollout as the start of an update records it, with a job's ID, which has left the server stage.
func begun(t *testing.T, r *machineRig, update, job string) Run {
	t.Helper()
	r.s.WithAudit(r.options.Audit)
	ctx := testsupport.Context(t)
	begin := Start{UpdateID: update, JobID: job, From: "v0.5.0", To: "v0.5.1", Rows: jobRows()}
	if err := r.s.InTx(ctx, func(tx *sql.Tx) error { return r.s.Begin(ctx, tx, begin) }); err != nil {
		t.Fatal(err)
	}
	run, found, err := r.s.RunByUpdate(ctx, nil, update)
	if err != nil || !found {
		t.Fatal(found, err)
	}
	return run
}

func serverEnded(t *testing.T, r *machineRig, update string, outcome selfupdatewire.Outcome) {
	t.Helper()
	r.s.WithAudit(r.options.Audit)
	ctx := testsupport.Context(t)
	err := r.s.InTx(ctx, func(tx *sql.Tx) error { return r.s.ServerEnded(ctx, tx, update, outcome, r.clock.Now()) })
	if err != nil {
		t.Fatal(err)
	}
}

// jobSays is the job in one line, its state and then each item as label, state and code.
func jobSays(t *testing.T, r *machineRig, id string) string {
	t.Helper()
	job, found, err := jobstore.New(r.db, r.clock.Now, nil).Get(testsupport.Context(t), id)
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		return "no job"
	}
	out := []string{job.State}
	for _, it := range job.Items {
		out = append(out, strings.TrimSpace(fmt.Sprintf("%s %s %s", it.Label, it.State, it.Code)))
	}
	return strings.Join(out, ", ")
}

// done is a driver's look that finds everything under way finished.
func done(p part) ([]observation, error) { return all(p, StateDone, ""), nil }

func wantJob(t *testing.T, r *machineRig, when, id, want string) {
	t.Helper()
	if got := jobSays(t, r, id); got != want {
		t.Fatalf("%s:\n got %s\nwant %s", when, got, want)
	}
}

// rowsSay is what the rows of a run make of each part's item: its state, by the worst of its rows.
func rowsSay(t *testing.T, r *machineRig, run Run) []string {
	t.Helper()
	rows, err := r.s.Rows(testsupport.Context(t), nil, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, p := range partsOf(run, rows, nil) {
		state := "skipped"
		switch {
		case p.failed():
			state = "failed"
		case p.underWay():
			state = "running"
		case p.has(StateQueued):
			state = "waiting"
		case !p.has(StateSkipped) && !p.has(StateManual):
			state = "done"
		}
		out = append(out, state)
	}
	return out
}

// follows has every commit from now on check that the job says what the rows of the run say.
func follows(t *testing.T, r *machineRig, update, jobID string) {
	t.Helper()
	r.s.committed = func() {
		ctx := testsupport.Context(t)
		run, found, err := r.s.RunByUpdate(ctx, nil, update)
		if err != nil || !found {
			t.Fatal(found, err)
		}
		job, found, err := jobstore.New(r.db, r.clock.Now, nil).Get(ctx, jobID)
		if err != nil || !found {
			t.Fatalf("after a commit: the job is not there: %v, %v", found, err)
		}
		var says []string
		for _, it := range job.Items {
			says = append(says, it.State)
		}
		open := job.State == "running"
		if open != run.State.Open() {
			t.Fatalf("after a commit: the job is %s and the run %s", job.State, run.State)
		}
		if want := rowsSay(t, r, run); open && !slices.Equal(says, want) {
			t.Fatalf("after a commit: the items are %q, the rows say %q", says, want)
		}
	}
}

// TestJobViewFollows: after every transition the job says what the rows say, in the same transaction. A halted rollout is
// a running job: it waits for a person.
func TestJobViewFollows(t *testing.T) {
	const (
		waiting = "running, Proxy: alpha waiting, Proxy: beta waiting, Agent: gamma skipped too_old"
		halted  = "running, Proxy: alpha done, Proxy: beta failed not_started, Agent: gamma skipped too_old"
	)
	r := newMachineRig(t)
	begun(t, r, "u1", "job-1")
	follows(t, r, "u1", "job-1")
	wantJob(t, r, "at the server stage", "job-1", waiting)
	serverEnded(t, r, "u1", selfupdatewire.OutcomeUpdated)
	r.drivers[KindProxy].look = func(p part) ([]observation, error) {
		if p.Key.EnvID == "b" {
			return all(p, StateFailed, ReasonNotStarted), nil
		}
		return all(p, StateDone, ""), nil
	}
	r.step(t)
	wantJob(t, r, "alpha opened", "job-1", "running, Proxy: alpha running, Proxy: beta waiting, Agent: gamma skipped too_old")
	r.passes(t, 6)
	wantJob(t, r, "beta failed", "job-1", halted)
	run, _, err := r.s.RunByUpdate(testsupport.Context(t), nil, "u1")
	if err != nil || run.State != RunHalted {
		t.Fatalf("the run is %s, %v", run.State, err)
	}

	// A server that starts marks every running job as interrupted. The coordinator's first pass takes that back.
	if _, err := jobstore.New(r.db, r.clock.Now, nil).MarkInterrupted(testsupport.Context(t)); err != nil {
		t.Fatal(err)
	}
	r.restart()
	r.step(t)
	wantJob(t, r, "after a restart", "job-1", halted)

	var failed Row
	for _, row := range rowsOfRun(t, r, run.ID) {
		if row.State == StateFailed {
			failed = row
		}
	}
	if err := r.s.Retry(testsupport.Context(t), run.ID, failed.ID, admin); err != nil {
		t.Fatal(err)
	}
	wantJob(t, r, "tried again", "job-1", "running, Proxy: alpha done, Proxy: beta waiting, Agent: gamma skipped too_old")
	r.passes(t, 4)
	wantJob(t, r, "failed again", "job-1", halted)
	if err := r.s.Skip(testsupport.Context(t), run.ID, failed.ID, admin); err != nil {
		t.Fatal(err)
	}
	r.passes(t, 2)
	wantJob(t, r, "skipped and finished", "job-1", "partial, Proxy: alpha done, Proxy: beta skipped after_failure, Agent: gamma skipped too_old")

	t.Run("all done", func(t *testing.T) {
		r := newMachineRig(t)
		ctx := testsupport.Context(t)
		r.s.WithAudit(r.options.Audit)
		rows := jobRows()[:3]
		start := Start{UpdateID: "u1", JobID: "job-1", Actor: selfupdatewire.Actor{ID: "u-1", Name: "alice"}, From: "v0.5.0", To: "v0.5.1", Rows: rows}
		if err := r.s.InTx(ctx, func(tx *sql.Tx) error { return r.s.Begin(ctx, tx, start) }); err != nil {
			t.Fatal(err)
		}
		serverEnded(t, r, "u1", selfupdatewire.OutcomeUpdated)
		r.drivers[KindProxy].look = done
		r.passes(t, 8)
		wantJob(t, r, "finished", "job-1", "done, Proxy: alpha done, Proxy: beta done")
		if job, _, err := jobstore.New(r.db, r.clock.Now, nil).Get(ctx, "job-1"); err != nil || job.Owner != "user:u-1" {
			t.Errorf("the job's owner is %q, %v", job.Owner, err)
		}
	})
	t.Run("ended by an admin", func(t *testing.T) {
		r := newMachineRig(t)
		run := begun(t, r, "u1", "job-1")
		follows(t, r, "u1", "job-1")
		serverEnded(t, r, "u1", selfupdatewire.OutcomeUpdated)
		r.drivers[KindProxy].look = func(p part) ([]observation, error) { return all(p, StateFailed, ReasonNotStarted), nil }
		r.passes(t, 4)
		if err := r.s.End(testsupport.Context(t), run.ID, admin); err != nil {
			t.Fatal(err)
		}
		wantJob(t, r, "ended", "job-1", "cancelled, Proxy: alpha failed not_started, Proxy: beta cancelled, Agent: gamma skipped too_old")
	})
	t.Run("the server's update rolled back", func(t *testing.T) {
		r := newMachineRig(t)
		begun(t, r, "u1", "job-1")
		serverEnded(t, r, "u1", selfupdatewire.OutcomeUpdated)
		r.drivers[KindProxy].look = func(p part) ([]observation, error) { return all(p, StateFailed, ReasonNotStarted), nil }
		r.passes(t, 4)
		// The next update closes the halted rollout; rolled back, it fails and the older one is halted again (D-48).
		begun(t, r, "u2", "job-2")
		wantJob(t, r, "closed by the next one", "job-1", "cancelled, Proxy: alpha failed not_started, Proxy: beta cancelled, Agent: gamma skipped too_old")
		wantJob(t, r, "the next one", "job-2", waiting)
		serverEnded(t, r, "u2", selfupdatewire.OutcomeRolledBack)
		wantJob(t, r, "rolled back", "job-2", "failed, Proxy: alpha skipped, Proxy: beta skipped, Agent: gamma skipped too_old")
		wantJob(t, r, "halted again", "job-1", "running, Proxy: alpha failed not_started, Proxy: beta waiting, Agent: gamma skipped too_old")
	})
	t.Run("another version runs at a start", func(t *testing.T) {
		r := newMachineRig(t)
		begun(t, r, "u1", "job-1")
		if err := r.s.Settle(testsupport.Context(t), "v0.6.0", false); err != nil {
			t.Fatal(err)
		}
		wantJob(t, r, "superseded", "job-1", "cancelled, Proxy: alpha cancelled, Proxy: beta cancelled, Agent: gamma skipped too_old")
	})
	t.Run("the job is written with the rows or not at all", func(t *testing.T) {
		r := newMachineRig(t)
		r.s.WithAudit(r.options.Audit)
		ctx := testsupport.Context(t)
		stop := errors.New("stop")
		start := Start{UpdateID: "u1", JobID: "job-1", From: "v0.5.0", To: "v0.5.1", Rows: jobRows()}
		err := r.s.InTx(ctx, func(tx *sql.Tx) error {
			if err := r.s.Begin(ctx, tx, start); err != nil {
				return err
			}
			return stop
		})
		if !errors.Is(err, stop) {
			t.Fatal(err)
		}
		wantJob(t, r, "rolled back with the rows", "job-1", "no job")
	})
}

func rowsOfRun(t *testing.T, r *machineRig, id string) []Row {
	t.Helper()
	rows, err := r.s.Rows(testsupport.Context(t), nil, id)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// TestJobViewIsAView: with its job gone or saying something else the rollout goes on the same way, and writes it over.
func TestJobViewIsAView(t *testing.T) {
	play := func(t *testing.T, meddle string) (seen []string, job string) {
		t.Helper()
		r := newMachineRig(t)
		run := begun(t, r, "u1", "job-1")
		serverEnded(t, r, "u1", selfupdatewire.OutcomeUpdated)
		r.drivers[KindProxy].look = done
		for range 10 {
			// The job is written when something changes, so it is meddled with only while something can still change.
			if before, _, err := r.s.RunByID(testsupport.Context(t), nil, run.ID); err != nil {
				t.Fatal(err)
			} else if meddle != "" && before.State.Open() {
				if _, err := r.db.Write.Exec(meddle); err != nil {
					t.Fatal(err)
				}
			}
			r.step(t)
			now, _, err := r.s.RunByID(testsupport.Context(t), nil, run.ID)
			if err != nil {
				t.Fatal(err)
			}
			seen = append(seen, string(now.State)+" "+strings.Join(rowsSay(t, r, now), " "))
		}
		for _, k := range r.drivers[KindProxy].opened {
			seen = append(seen, "opened "+k.EnvID)
		}
		return seen, jobSays(t, r, "job-1")
	}
	want, wantedJob := play(t, "")
	if want[len(want)-1] != "opened b" {
		t.Fatalf("the rollout did not go through: %q", want)
	}
	for name, meddle := range map[string]string{
		"gone":      `DELETE FROM jobs`,
		"ended":     `UPDATE jobs SET state = 'failed', finished_at = 1, items = '[]'`,
		"not there": `UPDATE jobs SET id = 'elsewhere-' || random()`,
	} {
		t.Run(name, func(t *testing.T) {
			got, job := play(t, meddle)
			if !slices.Equal(got, want) {
				t.Errorf("the rollout went\n%q\nwant\n%q", got, want)
			}
			if job != wantedJob {
				t.Errorf("the job says %s, want %s", job, wantedJob)
			}
		})
	}
}
