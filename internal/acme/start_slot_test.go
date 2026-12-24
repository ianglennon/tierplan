// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package acme

import (
	"context"
	"errors"
	"testing"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The single-run slot is reserved, not locked, while the job of a run is being written to the database: nothing that
// reads the manager waits for a busy database because of a start (phase 49 review, IN-A2).

// slowStart is a Persister whose first write of a start waits until the test lets it go.
type slowStart struct{ entered, release chan struct{} }

func (p *slowStart) Started(context.Context, jobs.Job) error {
	close(p.entered)
	<-p.release
	return nil
}

func (p *slowStart) Ended(context.Context, jobs.Job) error { return nil }

func scheduledRun() runParams {
	return runParams{trigger: TriggerSchedule, req: OrderRequest{Kind: KindIssue, Names: []string{testHost}}}
}

func TestStartBeingRecordedHoldsNoLock(t *testing.T) {
	t.Parallel()
	e := newMgrEnv(t)
	p := &slowStart{entered: make(chan struct{}), release: make(chan struct{})}
	hub := jobs.New(jobs.Options{Now: e.clock.Now, Store: p})
	t.Cleanup(hub.Close)
	e.hub = hub
	e.mgr = e.manager(e.inst, false)

	var rs RunStart
	var startErr error
	started := make(chan struct{})
	go func() {
		defer close(started)
		rs, startErr = e.mgr.startRun(context.Background(), scheduledRun())
	}()
	release := func() { close(p.release) }
	defer func() {
		if release != nil {
			release()
		}
	}()
	testsupport.Await(t, "the start to be written", p.entered)

	answered := make(chan struct{})
	go func() {
		defer close(answered)
		st, err := e.mgr.Status(context.Background())
		if err != nil || st.ActiveRun != nil {
			t.Errorf("Status = %+v, %v; want no run shown before it has a job ID", st.ActiveRun, err)
		}
		if _, err := e.mgr.startRun(context.Background(), scheduledRun()); !errors.Is(err, ErrRunActive) {
			t.Errorf("a second start = %v, want ErrRunActive", err)
		}
		if !e.mgr.runActive() {
			t.Error("the slot reads free while a run is being started")
		}
	}()
	testsupport.Await(t, "the status and a second start to be answered", answered)

	release()
	release = nil
	testsupport.Await(t, "the start to return", started)
	if startErr != nil {
		t.Fatal(startErr)
	}
	e.wait(rs)
	if e.mgr.runActive() {
		t.Error("the slot is still held after the run ended")
	}
}

func TestStartThatIsNotRecordedFreesTheSlot(t *testing.T) {
	t.Parallel()
	e, record := recordingMgrEnv(t)
	record.refuse.Store(true)

	_, err := e.mgr.startRun(jobs.WithRequest(testsupport.Context(t), &jobs.Request{}), scheduledRun())

	if !errors.Is(err, jobs.ErrNotRecorded) {
		t.Fatalf("startRun = %v, want ErrNotRecorded", err)
	}
	if e.mgr.runActive() {
		t.Error("the slot is still held")
	}
}

// startsAs is a JobStarter that does what the test says around the hub's start.
type startsAs func(ctx context.Context, spec jobs.Spec, run func(context.Context, *jobs.Reporter)) (jobs.Job, error)

func (f startsAs) StartFor(ctx context.Context, spec jobs.Spec, run func(context.Context, *jobs.Reporter)) (jobs.Job, error) {
	return f(ctx, spec, run)
}

func TestRunThatEndsBeforeItsStartReturnsLeavesTheSlotFree(t *testing.T) {
	t.Parallel()
	e := newMgrEnv(t)
	hub := e.hub
	e.mgr.d.Jobs = startsAs(func(ctx context.Context, spec jobs.Spec, run func(context.Context, *jobs.Reporter)) (jobs.Job, error) {
		job, err := hub.StartFor(ctx, spec, run)
		if err == nil {
			_, err = hub.Wait(testsupport.Context(t), job.ID)
		}
		return job, err
	})

	rs, err := e.mgr.startRun(context.Background(), scheduledRun())

	if err != nil || rs.JobID == "" {
		t.Fatalf("startRun = %+v, %v", rs, err)
	}
	if e.mgr.runActive() {
		t.Error("the ended run was put back into the slot")
	}
}

func TestStartThatPanicsFreesTheSlot(t *testing.T) {
	t.Parallel()
	e := newMgrEnv(t)
	e.mgr.d.Jobs = startsAs(func(context.Context, jobs.Spec, func(context.Context, *jobs.Reporter)) (jobs.Job, error) {
		panic("test: the start panics")
	})

	func() {
		defer func() {
			if recover() == nil {
				t.Error("the panic did not reach the caller")
			}
		}()
		_, _ = e.mgr.startRun(context.Background(), scheduledRun())
	}()

	if e.mgr.runActive() {
		t.Error("the slot is still held")
	}
}
