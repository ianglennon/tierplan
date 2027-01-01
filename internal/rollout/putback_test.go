// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/proto/testsupport"
)

// oneHost is a standalone proxy, one row.
var oneHost = site{id: "a", name: "a", proxies: []string{"n1"}}

// failing is a rig in which the proxy of a was opened and fails in the next pass.
func failing(t *testing.T) (*machineRig, *fakeDriver) {
	t.Helper()
	r := newMachineRig(t)
	r.plan(t, aRun(RunRunning), fleet(oneHost)...)
	r.step(t)
	d := r.drivers[KindProxy]
	d.look = func(p part) ([]observation, error) { return all(p, StateFailed, ReasonNotReady), nil }
	return r, d
}

// TestPutBackIsRecorded: what came of the way back ends in the row; one that fails itself is not_done and never a second
// failure, and while it runs the row has the note rolling_back.
func TestPutBackIsRecorded(t *testing.T) {
	broken := errors.New("the project could not be brought up")
	for name, c := range map[string]struct {
		answer Rollback
		err    error
		want   Rollback
	}{
		"done":      {RolledBackDone, nil, RolledBackDone},
		"unchanged": {RolledBackUnchanged, nil, RolledBackUnchanged},
		"not done":  {RolledBackNotDone, nil, RolledBackNotDone},
		"unknown":   {RolledBackUnknown, nil, RolledBackUnknown},
		"it fails":  {"", broken, RolledBackNotDone},
	} {
		t.Run(name, func(t *testing.T) {
			r, d := failing(t)
			var during Row
			d.putBack = func(part, bool) (Rollback, error) {
				during = r.row(t, "a-proxy-n1")
				return c.answer, c.err
			}
			if err := r.c.Step(testsupport.Context(t)); !errors.Is(err, c.err) {
				t.Fatalf("Step = %v, want %v", err, c.err)
			}
			if during.Note != NoteRollingBack || during.Rollback != "" {
				t.Errorf("while it ran the row had note %q and way back %q", during.Note, during.Rollback)
			}
			r.step(t)
			got := r.row(t, "a-proxy-n1")
			if got.State != StateFailed || got.Reason != ReasonNotReady || got.Rollback != c.want || got.Note != "" ||
				!got.EndedAt.Equal(begin) {
				t.Errorf("the row is %+v", got)
			}
			if len(d.backs) != 1 || r.run(t).State != RunHalted || !slices.Equal(r.actions(t), []string{AuditPartFailed}) {
				t.Errorf("put back %v, run %s, audited %v", d.backs, r.run(t).State, r.actions(t))
			}
		})
	}
}

// TestPutBackIsClaimed: one way back per failure, claimed in the database before it is made (D-29).
func TestPutBackIsClaimed(t *testing.T) {
	const id = "a-proxy-n1"
	step := func(t *testing.T, r *machineRig, want error) {
		t.Helper()
		if err := r.c.Step(testsupport.Context(t)); !errors.Is(err, want) || (want == nil && err != nil) {
			t.Fatalf("Step = %v, want %v", err, want)
		}
	}
	wantRow := func(t *testing.T, r *machineRig, claimed bool, back Rollback, run RunState) {
		t.Helper()
		got := r.row(t, id)
		if r.claimed(t, id) != claimed || got.Rollback != back || r.run(t).State != run {
			t.Fatalf("claimed %v, way back %q, run %s; want %v, %q, %s", r.claimed(t, id), got.Rollback, r.run(t).State, claimed, back, run)
		}
	}
	calls := func(t *testing.T, d *fakeDriver, again ...bool) {
		t.Helper()
		var got []bool
		for _, c := range d.backs {
			got = append(got, c.again)
		}
		if !slices.Equal(got, again) {
			t.Fatalf("PutBack was called with again %v, want %v", got, again)
		}
	}
	noManager := fmt.Errorf("no manager is connected: %w", ErrNotSent)

	t.Run("claimed before the call", func(t *testing.T) {
		r, d := failing(t)
		before := false
		d.putBack = func(part, bool) (Rollback, error) {
			before = r.claimed(t, id)
			return RolledBackDone, nil
		}
		step(t, r, nil)
		if !before {
			t.Error("the way back was asked before its claim was written")
		}
		step(t, r, nil)
		wantRow(t, r, true, RolledBackDone, RunHalted)
		calls(t, d, false)
	})

	t.Run("nothing sent, and it can pass", func(t *testing.T) {
		r, d := failing(t)
		d.putBack = func(part, bool) (Rollback, error) { return "", noManager }
		step(t, r, ErrNotSent)
		wantRow(t, r, false, "", RunRunning)
		step(t, r, ErrNotSent)
		r.clock.advance(PutBackRetryFor - time.Second)
		step(t, r, ErrNotSent)
		wantRow(t, r, false, "", RunRunning)
		r.clock.advance(time.Second)
		step(t, r, nil)
		wantRow(t, r, false, RolledBackNotDone, RunRunning)
		step(t, r, nil)
		wantRow(t, r, false, RolledBackNotDone, RunHalted)
		calls(t, d, false, false, false, false)
		if got := r.row(t, id); got.Note != "" || !got.EndedAt.Equal(begin) {
			t.Errorf("the row is %+v", got)
		}
	})

	t.Run("nothing sent, and it works in the end", func(t *testing.T) {
		r, d := failing(t)
		d.putBack = func(part, bool) (Rollback, error) { return "", noManager }
		step(t, r, ErrNotSent)
		d.putBack = nil
		step(t, r, nil)
		step(t, r, nil)
		wantRow(t, r, true, RolledBackDone, RunHalted)
		calls(t, d, false, false)
	})

	t.Run("nothing sent, and it cannot pass", func(t *testing.T) {
		r, d := failing(t)
		d.putBack = func(part, bool) (Rollback, error) {
			return "", errors.Join(errors.New("self-update is off"), ErrNotSent, ErrRefused)
		}
		step(t, r, nil)
		wantRow(t, r, false, RolledBackNotDone, RunRunning)
		step(t, r, nil)
		calls(t, d, false)
	})

	t.Run("no answer yet", func(t *testing.T) {
		r, d := failing(t)
		d.putBack = func(part, bool) (Rollback, error) { return "", nil }
		step(t, r, nil)
		wantRow(t, r, true, "", RunRunning)
		step(t, r, nil)
		wantRow(t, r, true, "", RunRunning)
		if got := r.row(t, id); got.Note != NoteRollingBack {
			t.Errorf("the row's note is %q", got.Note)
		}
		d.putBack = nil
		step(t, r, nil)
		step(t, r, nil)
		wantRow(t, r, true, RolledBackDone, RunHalted)
		calls(t, d, false, true, true)
	})

	// The rows as an earlier process left them: failed, the way back claimed.
	left := func(back Rollback) []Row {
		rows := fleet(oneHost)
		rows[0].State, rows[0].Reason, rows[0].Rollback = StateFailed, ReasonNotReady, back
		rows[0].EndedAt, rows[0].RollbackSentAt = begin, begin
		if back == "" {
			rows[0].Note = NoteRollingBack
		}
		return rows
	}

	t.Run("a claim of an earlier process", func(t *testing.T) {
		r := newMachineRig(t)
		r.plan(t, aRun(RunRunning), left("")...)
		step(t, r, nil)
		step(t, r, nil)
		calls(t, r.drivers[KindProxy], true)
		wantRow(t, r, true, RolledBackDone, RunHalted)
	})

	t.Run("a claim of an earlier process and nothing sent now", func(t *testing.T) {
		r := newMachineRig(t)
		r.plan(t, aRun(RunRunning), left("")...)
		d := r.drivers[KindProxy]
		d.putBack = func(part, bool) (Rollback, error) { return "", noManager }
		step(t, r, ErrNotSent)
		// The earlier process may have sent: the claim stays.
		wantRow(t, r, true, "", RunRunning)
		r.clock.advance(PutBackRetryFor)
		step(t, r, nil)
		wantRow(t, r, true, RolledBackNotDone, RunRunning)
		calls(t, d, true, true)
	})

	t.Run("an answer on record", func(t *testing.T) {
		r := newMachineRig(t)
		r.plan(t, aRun(RunRunning), left(RolledBackUnknown)...)
		step(t, r, nil)
		step(t, r, nil)
		calls(t, r.drivers[KindProxy])
		wantRow(t, r, true, RolledBackUnknown, RunHalted)
	})

	t.Run("a restart between the answers", func(t *testing.T) {
		r, d := failing(t)
		d.putBack = func(part, bool) (Rollback, error) { return "", nil }
		step(t, r, nil)
		r.restart()
		d.putBack = nil
		step(t, r, nil)
		wantRow(t, r, true, RolledBackDone, RunRunning)
		calls(t, d, false, true)
	})
}

// TestFailureAudit: one entry for each failed part, with codes only, and one for the end (D-33, D-34).
func TestFailureAudit(t *testing.T) {
	// What no entry may hold: an image reference, a command, the words of an engine.
	const image, engine = "ghcr.io/ianglennon/tierplan-ingress:v0.5.0@sha256:abc", "docker service update: no such image"
	clean := func(t *testing.T, entries []entry) {
		t.Helper()
		for _, e := range entries {
			for _, value := range []string{e.details, e.reason, e.targetID, e.targetType} {
				for _, banned := range []string{"ghcr.io", "sha256", "docker", "no such image"} {
					if strings.Contains(value, banned) {
						t.Errorf("an entry %s holds %q: %s", e.action, banned, value)
					}
				}
			}
		}
	}
	rows := fleet(site{id: "a", name: "a", proxies: []string{"n1", "n2"}})
	for i := range rows {
		rows[i].FromImage, rows[i].ToImage, rows[i].ServiceName = image, image, "tierplan-ingress"
	}

	for name, c := range map[string]struct {
		actorID, actorName string
		want               entry
	}{
		"by the person who started the update": {"u-1", "alice", entry{actorType: "user", actorID: "u-1", actorName: "alice"}},
		"by the system when that is not known": {"", "", entry{actorType: "system", actorID: "system:update", actorName: "system:update"}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newMachineRig(t)
			run := aRun(RunRunning)
			run.ActorID, run.ActorName = c.actorID, c.actorName
			r.plan(t, run, rows...)
			d := r.drivers[KindProxy]
			r.step(t)
			d.look = func(p part) ([]observation, error) {
				return []observation{
					{rowID: p.Rows[0].ID, state: StateFailed, reason: ReasonImageUnavailable},
					{rowID: p.Rows[1].ID, state: StateFailed, reason: ReasonNotStarted},
				}, nil
			}
			d.putBack = func(part, bool) (Rollback, error) { return "", errors.New(engine) }
			if err := r.c.Step(testsupport.Context(t)); err == nil {
				t.Fatal("the failed way back was not reported")
			}
			r.step(t)
			r.step(t)
			want := c.want
			want.action, want.targetType, want.targetID, want.result = AuditPartFailed, "tierplan", "v0.5.1", "failure"
			want.details = `{"environment_id":"a","kind":"proxy","reason":"image_unavailable","to":"v0.5.1","update_id":"update"}`
			got := r.entries(t)
			if len(got) != 1 || got[0] != want {
				t.Fatalf("audited %+v, want %+v", got, want)
			}
			clean(t, got)
		})
	}

	for name, rows := range map[string][]Row{"done": rows, "with nothing queued": nil} {
		t.Run("the end of a run "+name, func(t *testing.T) {
			r := newMachineRig(t)
			r.plan(t, aRun(RunRunning), rows...)
			r.drivers[KindProxy].look = func(p part) ([]observation, error) { return all(p, StateDone, ""), nil }
			for range 5 {
				r.step(t)
			}
			want := entry{
				actorType: "user", actorID: "u-1", actorName: "alice", action: AuditCompleted, targetType: "tierplan",
				targetID: "v0.5.1", result: "success", details: `{"from":"v0.5.0","to":"v0.5.1","update_id":"update"}`,
			}
			got := r.entries(t)
			if len(got) != 1 || got[0] != want {
				t.Fatalf("audited %+v, want %+v", got, want)
			}
			clean(t, got)
		})
	}

	t.Run("an entry that cannot be written", func(t *testing.T) {
		r, _ := failing(t)
		if _, err := r.db.Write.Exec(`CREATE TRIGGER noaudit BEFORE INSERT ON audit_log BEGIN SELECT RAISE(ABORT, 'the disk is full'); END`); err != nil {
			t.Fatal(err)
		}
		if err := r.c.Step(testsupport.Context(t)); err == nil {
			t.Fatal("a failure was recorded without its entry")
		}
		if got := r.row(t, "a-proxy-n1"); got.State != StateUpdating || len(r.drivers[KindProxy].backs) != 0 {
			t.Errorf("the row is %s and was put back %d times", got.State, len(r.drivers[KindProxy].backs))
		}
	})

	t.Run("no audit log", func(t *testing.T) {
		r, d := failing(t)
		r.options.Audit = nil
		r.restart()
		if err := r.c.Step(testsupport.Context(t)); err == nil {
			t.Fatal("a failure was recorded without an audit log")
		}
		if got := r.row(t, "a-proxy-n1").State; got != StateUpdating || len(d.backs) != 0 {
			t.Errorf("the row is %s and was put back %d times", got, len(d.backs))
		}
	})
}
