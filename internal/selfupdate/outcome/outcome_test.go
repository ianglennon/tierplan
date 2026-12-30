// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package outcome_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/backup"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/selfupdate/outcome"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/internal/vault"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

var (
	startedAt  = time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
	finishedAt = startedAt.Add(4 * time.Minute)
	toldAt     = startedAt.Add(5 * time.Minute)
)

var (
	fromRelease = selfupdatewire.Release{Version: "v0.5.0", Image: "tierplan:v0.5.0", ImageID: "sha256:old", Digest: "sha256:" + strings.Repeat("a", 64)}
	toRelease   = selfupdatewire.Release{Version: "v0.5.1", Image: "tierplan:v0.5.1", ImageID: "sha256:new", Digest: "sha256:" + strings.Repeat("b", 64)}
	starter     = selfupdatewire.Actor{ID: "u-1", Name: "alice"}
)

type fixture struct {
	dir    string
	vault  *vault.Vault
	folder *exchange.Folder
	deps   outcome.Deps
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	st := storetest.New(t)
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	v, err := vault.LoadOrCreate(key, t.TempDir(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(st.Path)
	f := &fixture{dir: dir, vault: v, folder: exchange.Open(dir)}
	f.use(st)
	return f
}

// use points the fixture at an open database of its data directory.
func (f *fixture) use(st *store.Store) {
	log := slog.New(slog.DiscardHandler)
	f.deps = outcome.Deps{
		Store: st, Folder: f.folder, Log: log,
		Audit: audit.NewWriter(st, f.vault, log, func() time.Time { return toldAt }),
		Jobs:  jobstore.New(st, func() time.Time { return toldAt }, log),
		Now:   func() time.Time { return toldAt },
	}
}

func start(updateID string) outcome.Start {
	return outcome.Start{UpdateID: updateID, JobID: "job-" + updateID, Actor: starter, From: fromRelease, To: toRelease, StartedAt: startedAt}
}

func result(updateID string, o selfupdatewire.Outcome, reason selfupdatewire.Reason) selfupdatewire.Result {
	step := selfupdatewire.StepUpdated
	if o != selfupdatewire.OutcomeUpdated {
		step = selfupdatewire.StepObserving
	}
	return selfupdatewire.Result{
		V: selfupdatewire.Version, UpdateID: updateID, Outcome: o, By: selfupdatewire.PartyHelper, Step: step, Reason: reason,
		From: fromRelease, To: toRelease, JobID: "job-" + updateID, Actor: starter, StartedAt: startedAt, FinishedAt: finishedAt,
	}
}

func (f *fixture) begin(t *testing.T, updateID string) {
	t.Helper()
	if err := outcome.Begin(context.Background(), f.deps, start(updateID)); err != nil {
		t.Fatalf("Begin: %v", err)
	}
}

func (f *fixture) deliver(t *testing.T, res selfupdatewire.Result) {
	t.Helper()
	if err := outcome.Deliver(context.Background(), f.deps, res); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
}

// write puts res into result.json, over what is there.
func (f *fixture) write(t *testing.T, res selfupdatewire.Result) {
	t.Helper()
	if err := f.folder.WriteResult(res); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) file(t *testing.T) selfupdatewire.Result {
	t.Helper()
	res, there, err := f.folder.ReadResult()
	if err != nil || !there {
		t.Fatalf("ReadResult = %v, %v; want a result", there, err)
	}
	return res
}

func (f *fixture) exec(t *testing.T, q string) {
	t.Helper()
	if _, err := f.deps.Store.Write.Exec(q); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

type row struct {
	action, actorType, actorID, actorName, targetType, target, result, reason, ip, userAgent string
	details                                                                                  map[string]string
}

// rows is the audit log, oldest first.
func (f *fixture) rows(t *testing.T) []row {
	t.Helper()
	res, err := f.deps.Store.Read.Query(`SELECT action, actor_type, actor_id, actor_name, target_type, target_id, result, reason, ip, user_agent, details FROM audit_log ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Close() }()
	var out []row
	for res.Next() {
		var r row
		var details string
		if err := res.Scan(&r.action, &r.actorType, &r.actorID, &r.actorName, &r.targetType, &r.target, &r.result, &r.reason, &r.ip, &r.userAgent, &details); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(details), &r.details); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := res.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func (f *fixture) actions(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, r := range f.rows(t) {
		out = append(out, r.action)
	}
	return out
}

func (f *fixture) wantActions(t *testing.T, want ...string) {
	t.Helper()
	if got := f.actions(t); !slices.Equal(got, want) {
		t.Errorf("audit actions = %q, want %q", got, want)
	}
}

// job is the job of that ID, and false when there is none.
func (f *fixture) job(t *testing.T, id string) (jobs.Job, bool) {
	t.Helper()
	job, ok, err := f.deps.Jobs.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return job, ok
}

func (f *fixture) wantJob(t *testing.T, updateID, state, code string) {
	t.Helper()
	job, ok := f.job(t, "job-"+updateID)
	if !ok {
		t.Errorf("there is no job of %s", updateID)
		return
	}
	if job.Kind != jobstore.SelfUpdateJobKind || job.State != state || job.Owner != "user:u-1" || len(job.Items) != 1 || job.Items[0].Code != code {
		t.Errorf("job = %+v, want a %s update of user:u-1 with the code %q", job, state, code)
	}
}

// meta is every value of app_meta whose key starts with selfupdate_.
func (f *fixture) meta(t *testing.T) map[string]string {
	t.Helper()
	res, err := f.deps.Store.Read.Query(`SELECT key, value FROM app_meta WHERE key LIKE 'selfupdate%'`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Close() }()
	out := map[string]string{}
	for res.Next() {
		var k, v string
		if err := res.Scan(&k, &v); err != nil {
			t.Fatal(err)
		}
		out[k] = v
	}
	if err := res.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func (f *fixture) wantPending(t *testing.T, updateID string) {
	t.Helper()
	s, ok, err := outcome.Pending(context.Background(), f.deps)
	if err != nil {
		t.Fatal(err)
	}
	if ok != (updateID != "") || s.UpdateID != updateID {
		t.Errorf("Pending = %q, %v; want %q", s.UpdateID, ok, updateID)
	}
}

func (f *fixture) verify(t *testing.T) {
	t.Helper()
	res, err := audit.Verify(context.Background(), f.deps.Store, f.vault)
	if err != nil {
		t.Fatal(err)
	}
	if res.Broken != nil || res.Entries != len(f.rows(t)) {
		t.Errorf("verify = %+v, want an unbroken chain", res)
	}
}

func TestBegin(t *testing.T) {
	t.Parallel()

	t.Run("all three", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		s := start("up-1")
		s.IP, s.UserAgent = "203.0.113.9", "test/1.0"
		if err := outcome.Begin(context.Background(), f.deps, s); err != nil {
			t.Fatal(err)
		}
		f.wantJob(t, "up-1", jobs.JobRunning, "")
		rows := f.rows(t)
		if len(rows) != 1 {
			t.Fatalf("audit rows = %+v, want one", rows)
		}
		r := rows[0]
		if r.action != audit.ActionUpdateStarted || r.actorType != "user" || r.actorID != "u-1" || r.actorName != "alice" ||
			r.targetType != audit.TargetTypeTierPlan || r.target != "v0.5.1" || r.result != "success" || r.ip != "203.0.113.9" || r.userAgent != "test/1.0" {
			t.Errorf("row = %+v", r)
		}
		want := map[string]string{"update_id": "up-1", "from": "v0.5.0", "to": "v0.5.1", "from_digest": fromRelease.Digest, "to_digest": toRelease.Digest}
		if !maps.Equal(r.details, want) {
			t.Errorf("details = %v, want %v", r.details, want)
		}
		got, ok, err := outcome.Pending(context.Background(), f.deps)
		if err != nil || !ok {
			t.Fatalf("Pending = %v, %v; want the note", ok, err)
		}
		if note := start("up-1"); got != note {
			t.Errorf("Pending = %+v, want %+v without the client's address", got, note)
		}
		f.verify(t)
	})

	for name, trigger := range map[string]string{
		"no job row":   `CREATE TRIGGER t BEFORE INSERT ON jobs BEGIN SELECT RAISE(ABORT, 'test'); END`,
		"no audit row": `CREATE TRIGGER t BEFORE INSERT ON audit_log BEGIN SELECT RAISE(ABORT, 'test'); END`,
		"no note":      `CREATE TRIGGER t BEFORE INSERT ON app_meta WHEN NEW.key = 'selfupdate_pending' BEGIN SELECT RAISE(ABORT, 'test'); END`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.exec(t, trigger)
			if err := outcome.Begin(context.Background(), f.deps, start("up-1")); err == nil {
				t.Fatal("Begin = nil, want the database's error")
			}
			if job, ok := f.job(t, "job-up-1"); ok {
				t.Errorf("a job was left: %+v", job)
			}
			f.wantActions(t)
			f.wantPending(t, "")
		})
	}

	t.Run("the caller's context has ended", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := outcome.Begin(ctx, f.deps, start("up-1")); err != nil {
			t.Fatal(err)
		}
		f.wantPending(t, "up-1")
	})
}

func TestDeliver(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		outcome       selfupdatewire.Outcome
		reason        selfupdatewire.Reason
		action, audit string
		state, code   string
	}{
		{selfupdatewire.OutcomeUpdated, "", audit.ActionUpdateCompleted, "success", jobs.JobDone, ""},
		{selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited, audit.ActionUpdateRolledBack, "failure", jobs.JobFailed, "exited"},
		{selfupdatewire.OutcomeFailed, selfupdatewire.ReasonStopFailed, audit.ActionUpdateFailed, "failure", jobs.JobFailed, "stop_failed"},
	} {
		t.Run(string(tc.outcome), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.begin(t, "up-1")
			// The start of the server that runs after the update marks what was running as interrupted.
			if _, err := f.deps.Jobs.MarkInterrupted(context.Background()); err != nil {
				t.Fatal(err)
			}
			res := result("up-1", tc.outcome, tc.reason)
			f.write(t, res)
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			if err := outcome.Deliver(ctx, f.deps, res); err != nil {
				t.Fatalf("Deliver with an ended context: %v", err)
			}

			f.wantActions(t, audit.ActionUpdateStarted, tc.action)
			if rows := f.rows(t); len(rows) == 2 {
				r := rows[1]
				if r.actorType != "user" || r.actorID != "u-1" || r.actorName != "alice" || r.targetType != audit.TargetTypeTierPlan ||
					r.target != "v0.5.1" || r.result != tc.audit {
					t.Errorf("row = %+v", r)
				}
			}
			f.wantJob(t, "up-1", tc.state, tc.code)
			f.wantPending(t, "")
			got := f.file(t)
			if !got.DeliveredAt.Equal(toldAt) {
				t.Errorf("deliveredAt = %v, want %v", got.DeliveredAt, toldAt)
			}
			got.DeliveredAt = time.Time{}
			if got != res {
				t.Errorf("the file = %+v, want %+v besides deliveredAt", got, res)
			}
			f.verify(t)
		})
	}

	t.Run("without an actor", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		res := result("up-1", selfupdatewire.OutcomeUpdated, "")
		res.Actor = selfupdatewire.Actor{}
		f.deliver(t, res)
		rows := f.rows(t)
		if len(rows) != 1 || rows[0].actorType != "system" || rows[0].actorID != "system:update" || rows[0].actorName != "system:update" {
			t.Errorf("rows = %+v, want one by system:update", rows)
		}
		if job, ok := f.job(t, "job-up-1"); !ok || job.Owner != "" {
			t.Errorf("job = %+v, %v; want one that is nobody's", job, ok)
		}
	})

	t.Run("the file holds another result", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		other := result("up-2", selfupdatewire.OutcomeFailed, selfupdatewire.ReasonStopFailed)
		f.write(t, other)
		f.deliver(t, result("up-1", selfupdatewire.OutcomeUpdated, ""))
		if got := f.file(t); got != other {
			t.Errorf("the file = %+v, want it left alone", got)
		}
		f.wantActions(t, audit.ActionUpdateCompleted)
	})

	t.Run("a database that cannot be written", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.begin(t, "up-1")
		res := result("up-1", selfupdatewire.OutcomeUpdated, "")
		f.write(t, res)
		f.exec(t, `CREATE TRIGGER t BEFORE INSERT ON app_meta WHEN NEW.key LIKE 'selfupdate_delivered:%' BEGIN SELECT RAISE(ABORT, 'test'); END`)
		if err := outcome.Deliver(context.Background(), f.deps, res); err == nil {
			t.Fatal("Deliver = nil, want the database's error")
		}
		f.wantActions(t, audit.ActionUpdateStarted)
		f.wantJob(t, "up-1", jobs.JobRunning, "")
		f.wantPending(t, "up-1")
		if got := f.file(t); !got.DeliveredAt.IsZero() {
			t.Errorf("deliveredAt = %v, want it unset", got.DeliveredAt)
		}
	})
}

func TestDeliverTwice(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.begin(t, "up-1")
	res := result("up-1", selfupdatewire.OutcomeUpdated, "")
	f.write(t, res)
	f.deliver(t, res)
	job, _ := f.job(t, "job-up-1")
	f.deliver(t, res)
	f.deliver(t, f.file(t))
	f.wantActions(t, audit.ActionUpdateStarted, audit.ActionUpdateCompleted)
	if again, _ := f.job(t, "job-up-1"); fmt.Sprint(again) != fmt.Sprint(job) {
		t.Errorf("job = %+v, want %+v", again, job)
	}
	f.verify(t)
}

func TestDeliverAtOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.begin(t, "up-1")
	res := result("up-1", selfupdatewire.OutcomeUpdated, "")
	f.write(t, res)
	var wg sync.WaitGroup
	gate := make(chan struct{})
	for range 8 {
		wg.Go(func() {
			<-gate
			if err := outcome.Deliver(context.Background(), f.deps, res); err != nil {
				t.Errorf("Deliver: %v", err)
			}
		})
	}
	close(gate)
	wg.Wait()
	f.wantActions(t, audit.ActionUpdateStarted, audit.ActionUpdateCompleted)
	f.wantJob(t, "up-1", jobs.JobDone, "")
	if got := f.file(t); !got.DeliveredAt.Equal(toldAt) {
		t.Errorf("deliveredAt = %v, want %v", got.DeliveredAt, toldAt)
	}
	f.verify(t)
}

// A process that ends between the transaction and the write of deliveredAt leaves the file without it and the database
// with the outcome.
func TestDeliverAfterCrash(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.begin(t, "up-1")
	res := result("up-1", selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited)
	f.write(t, res)
	f.deliver(t, res)
	f.write(t, res) // as the crash leaves it
	f.deliver(t, f.file(t))
	f.wantActions(t, audit.ActionUpdateStarted, audit.ActionUpdateRolledBack)
	if got := f.file(t); !got.DeliveredAt.Equal(toldAt) {
		t.Errorf("deliveredAt = %v, want the next call to set it", got.DeliveredAt)
	}
}

func TestDeliverIntoTheRestoredDatabase(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	record := func(action string) {
		t.Helper()
		if err := f.deps.Audit.Record(ctx, audit.Entry{Actor: audit.SystemBackup, Action: action, Result: audit.ResultSuccess}); err != nil {
			t.Fatal(err)
		}
	}
	record("test.before")
	f.begin(t, "up-1")
	name := backup.PreUpdateName("v0.5.0", startedAt)
	if err := backup.PreUpdateSnapshot(ctx, f.dir, name); err != nil {
		t.Fatal(err)
	}
	record("test.after_the_snapshot")
	record("test.after_the_snapshot_too")
	if err := f.deps.Store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := backup.PutBack(f.dir, name, func(string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, f.dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	f.use(st)
	if _, err := f.deps.Jobs.MarkInterrupted(ctx); err != nil {
		t.Fatal(err)
	}

	res := result("up-1", selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonUnhealthy)
	res.DataRestored = true
	f.write(t, res)
	f.deliver(t, res)

	f.wantActions(t, "test.before", audit.ActionUpdateStarted, audit.ActionUpdateRolledBack)
	f.wantJob(t, "up-1", jobs.JobFailed, "unhealthy")
	f.wantPending(t, "")
	f.verify(t)
}

// A restore of an older backup brings a database that does not know of the update, and result.json still lies beside it.
func TestDeliverNotToAnOlderBackup(t *testing.T) {
	t.Parallel()
	told := result("up-1", selfupdatewire.OutcomeUpdated, "")
	told.DeliveredAt = toldAt.Add(-time.Minute)

	for name, prepare := range map[string]func(*testing.T, *fixture){
		"no note":                 func(*testing.T, *fixture) {},
		"the note of another one": func(t *testing.T, f *fixture) { f.begin(t, "up-0") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			prepare(t, f)
			f.write(t, told)
			before, meta := f.actions(t), f.meta(t)
			f.deliver(t, told)
			f.wantActions(t, before...)
			if _, ok := f.job(t, "job-up-1"); ok {
				t.Error("a job was written")
			}
			if got := f.meta(t); !maps.Equal(got, meta) {
				t.Errorf("app_meta = %v, want %v", got, meta)
			}
			if got := f.file(t); got != told {
				t.Errorf("the file = %+v, want it left alone", got)
			}
		})
	}

	t.Run("the note of this very update", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.begin(t, "up-1")
		f.write(t, told)
		f.deliver(t, told)
		f.deliver(t, told)
		f.wantActions(t, audit.ActionUpdateStarted, audit.ActionUpdateCompleted)
		f.wantPending(t, "")
		if got := f.file(t); got != told {
			t.Errorf("the file = %+v, want the deliveredAt it had", got)
		}
	})
}

// Going back by hand from a good update brings the snapshot from before it, which holds the note, beside a result that
// says updated. The old version must not say that TierPlan was updated to the new one (B-IN-02).
func TestDeliverToTheVersionBeforeAGoodUpdate(t *testing.T) {
	t.Parallel()
	told := result("up-1", selfupdatewire.OutcomeUpdated, "")
	told.DeliveredAt = toldAt.Add(-time.Minute)
	for version, bell := range map[string]bool{"v0.5.0": false, "v0.5.1": true} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.deps.Version = version
			f.begin(t, "up-1")
			f.write(t, told)
			f.deliver(t, told)
			f.wantActions(t, audit.ActionUpdateStarted, audit.ActionUpdateCompleted)
			f.wantJob(t, "up-1", jobs.JobDone, "")
			f.wantPending(t, "")
			if s, there := f.last(t); there != bell {
				t.Errorf("Last = %+v, %v; want one: %v", s, there, bell)
			}
		})
	}
}

// The helper can turn its own rolled_back into failed, after a server told the first (D-36). It may keep the deliveredAt
// that it finds in the file.
func TestDeliverTwoOutcomes(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.begin(t, "up-1")
	first := result("up-1", selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited)
	f.write(t, first)
	f.deliver(t, first)

	second := f.file(t)
	second.Outcome, second.Reason = selfupdatewire.OutcomeFailed, selfupdatewire.ReasonOldUnhealthy
	second.FinishedAt = finishedAt.Add(3 * time.Minute)
	f.write(t, second)
	f.deliver(t, second)
	f.deliver(t, second)
	f.deliver(t, first)

	f.wantActions(t, audit.ActionUpdateStarted, audit.ActionUpdateRolledBack, audit.ActionUpdateFailed)
	f.wantJob(t, "up-1", jobs.JobFailed, "old_unhealthy")
	f.verify(t)
}

// The result that ends an update which never had a plan says by the note whether it was of a service.
func TestSettleUnfinishedOfAService(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	s := start("up-1")
	s.Service = true
	if err := outcome.Begin(context.Background(), f.deps, s); err != nil {
		t.Fatal(err)
	}
	if err := outcome.SettleUnfinished(context.Background(), f.deps); err != nil {
		t.Fatal(err)
	}
	if got := f.file(t); !got.Service || got.Reason != selfupdatewire.ReasonServerStopped {
		t.Errorf("result = %+v, want one of a service", got)
	}
}

func TestSettleUnfinished(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	settle := func(t *testing.T, f *fixture) {
		t.Helper()
		if err := outcome.SettleUnfinished(ctx, f.deps); err != nil {
			t.Fatalf("SettleUnfinished: %v", err)
		}
	}
	stopped := selfupdatewire.Result{
		V: selfupdatewire.Version, UpdateID: "up-1", Outcome: selfupdatewire.OutcomeFailed, By: selfupdatewire.PartyServer,
		Reason: selfupdatewire.ReasonServerStopped, From: fromRelease, To: toRelease, NothingChanged: true,
		JobID: "job-up-1", Actor: starter, StartedAt: startedAt, FinishedAt: toldAt, DeliveredAt: toldAt,
	}
	check := func(t *testing.T, f *fixture) {
		t.Helper()
		if got := f.file(t); got != stopped {
			t.Errorf("result = %+v, want %+v", got, stopped)
		}
		f.wantJob(t, "up-1", jobs.JobFailed, "server_stopped")
		f.wantPending(t, "")
		f.verify(t)
	}

	t.Run("a note and nothing else", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.begin(t, "up-1")
		settle(t, f)
		settle(t, f)
		f.wantActions(t, audit.ActionUpdateStarted, audit.ActionUpdateFailed)
		check(t, f)
	})

	t.Run("no note", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		settle(t, f)
		if _, there, err := f.folder.ReadResult(); there || err != nil {
			t.Errorf("ReadResult = %v, %v; want no result", there, err)
		}
		f.wantActions(t)
	})

	t.Run("the result of an earlier update is still there", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		old := result("up-0", selfupdatewire.OutcomeUpdated, "")
		old.DeliveredAt = toldAt.Add(-time.Hour)
		f.write(t, old)
		f.begin(t, "up-1")
		settle(t, f)
		f.wantActions(t, audit.ActionUpdateStarted, audit.ActionUpdateFailed)
		check(t, f)
	})

	t.Run("an earlier result that was never told is told first", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.write(t, result("up-0", selfupdatewire.OutcomeUpdated, ""))
		f.begin(t, "up-1")
		settle(t, f)
		f.wantActions(t, audit.ActionUpdateStarted, audit.ActionUpdateCompleted, audit.ActionUpdateFailed)
		check(t, f)
	})

	t.Run("a result of this update stands", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.begin(t, "up-1")
		res := result("up-1", selfupdatewire.OutcomeFailed, selfupdatewire.ReasonSnapshotFailed)
		f.write(t, res)
		settle(t, f)
		f.wantActions(t, audit.ActionUpdateStarted, audit.ActionUpdateFailed)
		f.wantJob(t, "up-1", jobs.JobFailed, "snapshot_failed")
		if got := f.file(t); got.Reason != selfupdatewire.ReasonSnapshotFailed || got.By != selfupdatewire.PartyHelper {
			t.Errorf("result = %+v, want the one that was there", got)
		}
	})

	t.Run("a result that cannot be read", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.begin(t, "up-1")
		f.write(t, result("up-1", selfupdatewire.OutcomeUpdated, ""))
		broken := []byte("{")
		if err := os.WriteFile(f.folder.Path(selfupdatewire.ResultFile), broken, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := outcome.SettleUnfinished(ctx, f.deps); err == nil {
			t.Error("SettleUnfinished = nil, want the read's error")
		}
		f.wantPending(t, "up-1")
	})
}

func TestDeliverDetails(t *testing.T) {
	t.Parallel()
	const canary = "canary: Error response from daemon"
	keys := func(t *testing.T, f *fixture) map[string]string {
		t.Helper()
		rows := f.rows(t)
		if len(rows) != 1 {
			t.Fatalf("rows = %+v, want one", rows)
		}
		return rows[0].details
	}
	base := map[string]string{"update_id": "up-1", "from": "v0.5.0", "to": "v0.5.1", "from_digest": fromRelease.Digest, "to_digest": toRelease.Digest}
	with := func(more map[string]string) map[string]string {
		out := maps.Clone(base)
		maps.Copy(out, more)
		return out
	}

	t.Run("every key", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		res := result("up-1", selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited)
		code := 137
		res.ExitCode = &code
		f.deliver(t, res)
		want := with(map[string]string{"step": "observing", "reason": "exited", "exit_code": "137"})
		if got := keys(t, f); !maps.Equal(got, want) {
			t.Errorf("details = %v, want %v", got, want)
		}
	})

	t.Run("nothing to say", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		res := result("up-1", selfupdatewire.OutcomeUpdated, "")
		res.Step = ""
		f.deliver(t, res)
		if got := keys(t, f); !maps.Equal(got, base) {
			t.Errorf("details = %v, want %v", got, base)
		}
	})

	t.Run("words that are not the format's", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.begin(t, "up-1")
		res := result("up-1", canary, canary)
		res.Step = canary
		f.write(t, res)
		f.deliver(t, res)
		f.wantActions(t, audit.ActionUpdateStarted, audit.ActionUpdateFailed)
		rows := f.rows(t)
		want := with(map[string]string{"step": "unknown", "reason": "unknown"})
		if len(rows) == 2 && !maps.Equal(rows[1].details, want) {
			t.Errorf("details = %v, want %v", rows[1].details, want)
		}
		job, _ := f.job(t, "job-up-1")
		if all := fmt.Sprint(rows, job, f.meta(t)); strings.Contains(all, "canary") {
			t.Errorf("the database holds the text of the file: %s", all)
		}
		f.wantJob(t, "up-1", jobs.JobFailed, "unknown")
		if got := f.file(t); !got.DeliveredAt.Equal(toldAt) {
			t.Errorf("deliveredAt = %v, want it set", got.DeliveredAt)
		}
	})
}

// last is what waits for an admin, and false when nothing does.
func (f *fixture) last(t *testing.T) (outcome.Summary, bool) {
	t.Helper()
	s, there, err := outcome.Last(context.Background(), f.deps)
	if err != nil {
		t.Fatalf("Last: %v", err)
	}
	return s, there
}

func (f *fixture) dismiss(t *testing.T, updateID string, out selfupdatewire.Outcome) error {
	t.Helper()
	return outcome.Dismiss(context.Background(), f.deps, updateID, out, audit.Entry{
		Actor: audit.Actor{Type: audit.ActorUser, ID: "u-2", Name: "bob"}, Action: audit.ActionWarningAcknowledged,
		TargetType: "update_outcome", TargetID: updateID, Result: audit.ResultSuccess,
	})
}

// What the bell says is written with the outcome's audit row, so that there is never one without the other.
func TestDeliverKeepsTheLast(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		change func(*selfupdatewire.Result)
		want   outcome.Summary
	}{
		{"updated", func(r *selfupdatewire.Result) { r.Outcome, r.Reason = selfupdatewire.OutcomeUpdated, "" },
			outcome.Summary{Outcome: selfupdatewire.OutcomeUpdated, StartedBy: "alice"}},
		{"rolled back", func(r *selfupdatewire.Result) { r.DataRestored = true },
			outcome.Summary{Outcome: selfupdatewire.OutcomeRolledBack, DataRestored: true, StartedBy: "alice"}},
		{"nothing changed, by nobody known", func(r *selfupdatewire.Result) {
			r.Outcome, r.NothingChanged, r.Actor = selfupdatewire.OutcomeFailed, true, selfupdatewire.Actor{}
		}, outcome.Summary{Outcome: selfupdatewire.OutcomeFailed, NothingChanged: true}},
		{"an outcome that is not the format's", func(r *selfupdatewire.Result) { r.Outcome = "of_a_later_format" },
			outcome.Summary{Outcome: selfupdatewire.OutcomeFailed, StartedBy: "alice"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			if s, there := f.last(t); there {
				t.Fatalf("Last before any update = %+v", s)
			}
			res := result("up-1", selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited)
			tc.change(&res)
			f.begin(t, "up-1")
			f.deliver(t, res)
			want := tc.want
			want.UpdateID, want.From, want.To, want.FinishedAt = "up-1", "v0.5.0", "v0.5.1", finishedAt
			if got, there := f.last(t); !there || got != want {
				t.Errorf("Last = %+v, %v; want %+v", got, there, want)
			}
		})
	}

	for name, trigger := range map[string]string{
		"no entry for the bell": `CREATE TRIGGER t BEFORE INSERT ON app_meta WHEN NEW.key = 'selfupdate_last' BEGIN SELECT RAISE(ABORT, 'test'); END`,
		"no audit row":          `CREATE TRIGGER t BEFORE INSERT ON audit_log BEGIN SELECT RAISE(ABORT, 'test'); END`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.begin(t, "up-1")
			f.exec(t, trigger)
			if err := outcome.Deliver(context.Background(), f.deps, result("up-1", selfupdatewire.OutcomeUpdated, "")); err == nil {
				t.Fatal("Deliver = nil, want the database's error")
			}
			f.wantActions(t, audit.ActionUpdateStarted)
			f.wantPending(t, "up-1")
			f.wantJob(t, "up-1", jobs.JobRunning, "")
			if v, there := f.meta(t)["selfupdate_last"]; there {
				t.Errorf("selfupdate_last = %q, want none", v)
			}
		})
	}
}

// One admin's dismissal is the install's, lasts, and never takes away a newer outcome (D-63, D-71).
func TestDismiss(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const back, failed = selfupdatewire.OutcomeRolledBack, selfupdatewire.OutcomeFailed
	if err := f.dismiss(t, "up-1", back); !errors.Is(err, outcome.ErrNotLast) {
		t.Errorf("with no outcome: %v, want ErrNotLast", err)
	}
	f.begin(t, "up-1")
	res := result("up-1", selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited)
	f.write(t, res)
	f.deliver(t, res)
	for _, id := range []string{"", "up-0"} {
		if err := f.dismiss(t, id, back); !errors.Is(err, outcome.ErrNotLast) {
			t.Errorf("dismiss %q: %v, want ErrNotLast", id, err)
		}
	}
	for _, out := range []selfupdatewire.Outcome{"", failed} {
		if err := f.dismiss(t, "up-1", out); !errors.Is(err, outcome.ErrNotLast) {
			t.Errorf("dismiss the outcome %q: %v, want ErrNotLast", out, err)
		}
	}
	f.wantActions(t, audit.ActionUpdateStarted, audit.ActionUpdateRolledBack)

	if err := f.dismiss(t, "up-1", back); err != nil {
		t.Fatalf("dismiss: %v", err)
	}
	if s, there := f.last(t); there {
		t.Errorf("Last after the dismissal = %+v", s)
	}
	if err := f.dismiss(t, "up-1", back); err != nil {
		t.Errorf("a second dismissal: %v", err)
	}
	// A start of the server tells the same result again, which brings nothing back.
	f.deliver(t, f.file(t))
	if s, there := f.last(t); there {
		t.Errorf("Last after the same result again = %+v", s)
	}
	if got := f.actions(t); len(got) < 3 || !slices.Equal(got[:3], []string{audit.ActionUpdateStarted, audit.ActionUpdateRolledBack, audit.ActionWarningAcknowledged}) {
		t.Errorf("audit actions = %q", got)
	}

	// The second word of the same update is news.
	second := f.file(t)
	second.Outcome, second.Reason = selfupdatewire.OutcomeFailed, selfupdatewire.ReasonOldUnhealthy
	f.write(t, second)
	f.deliver(t, second)
	if s, there := f.last(t); !there || s.Outcome != selfupdatewire.OutcomeFailed {
		t.Errorf("Last after the second outcome = %+v, %v", s, there)
	}

	// The older entry does not put the second away.
	if err := f.dismiss(t, "up-1", back); !errors.Is(err, outcome.ErrNotLast) {
		t.Errorf("the first outcome after the second: %v, want ErrNotLast", err)
	}
	if _, there := f.last(t); !there {
		t.Error("the second outcome is gone")
	}

	// So is the next update, and nothing is said while it runs.
	if err := f.dismiss(t, "up-1", failed); err != nil {
		t.Fatal(err)
	}
	f.begin(t, "up-2")
	if s, there := f.last(t); there {
		t.Errorf("Last while an update runs = %+v", s)
	}
	f.deliver(t, result("up-2", selfupdatewire.OutcomeUpdated, ""))
	if s, there := f.last(t); !there || s.UpdateID != "up-2" {
		t.Errorf("Last after the next update = %+v, %v", s, there)
	}
	f.verify(t)
}
