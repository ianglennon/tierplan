// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package jobs_test

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// stoppableHub is a hub whose owner the test can declare to be stopping, as the server does with its signal context.
func stoppableHub(t *testing.T) (*jobs.Hub, *atomic.Bool) {
	t.Helper()
	stop := &atomic.Bool{}
	h := jobs.New(jobs.Options{Stopping: stop.Load})
	t.Cleanup(h.Close)
	return h, stop
}

// parked is a run that does before, says it has, waits to be released whatever its context says, and then does after.
func parked(ready chan<- struct{}, release <-chan struct{}, before, after func(*jobs.Reporter)) func(context.Context, *jobs.Reporter) {
	return func(_ context.Context, r *jobs.Reporter) {
		if before != nil {
			before(r)
		}
		close(ready)
		<-release
		if after != nil {
			after(r)
		}
	}
}

func startJob(t *testing.T, h *jobs.Hub, spec jobs.Spec, run func(context.Context, *jobs.Reporter)) jobs.Job {
	t.Helper()
	job, err := h.Start(spec, run)
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func running(id string) func(*jobs.Reporter) {
	return func(r *jobs.Reporter) {
		r.Update(id, func(it *jobs.Item) { it.State = jobs.ItemRunning })
	}
}

func finish(id, state, code string) func(*jobs.Reporter) {
	return func(r *jobs.Reporter) { r.Finish(id, state, code, "", nil) }
}

func inTurn(steps ...func(*jobs.Reporter)) func(*jobs.Reporter) {
	return func(r *jobs.Reporter) {
		for _, step := range steps {
			step(r)
		}
	}
}

// wantCut checks that an item reads as cut off by the server stopping.
func wantCut(t *testing.T, it jobs.Item) {
	t.Helper()
	if it.State != jobs.ItemFailed || it.Code != jobs.CodeInterrupted || it.Message != "TierPlan stopped before this step finished." {
		t.Errorf("item %s = %q %q %q, want failed, interrupted and the sentence about the stop", it.ID, it.State, it.Code, it.Message)
	}
}

func wantState(t *testing.T, job jobs.Job, state string) {
	t.Helper()
	if job.State != state {
		t.Fatalf("job state = %q, want %q (items %+v)", job.State, state, job.Items)
	}
	if job.FinishedAt.IsZero() {
		t.Error("the job has no finish time")
	}
}

// Every order in which a stop of the server and a cancel can reach a job (D-06, D-43).
func TestInterrupted(t *testing.T) {
	t.Parallel()

	t.Run("close cuts a running item and keeps the finished one", func(t *testing.T) {
		t.Parallel()
		h := jobs.New(jobs.Options{})
		t.Cleanup(h.Close)
		ready := make(chan struct{})
		job := startJob(t, h, twoItems("u"), func(ctx context.Context, r *jobs.Reporter) {
			r.Finish("n1", jobs.ItemDone, "", "", map[string]string{"digest": "sha256:1"})
			r.Update("n2", func(it *jobs.Item) { it.State = jobs.ItemRunning })
			close(ready)
			<-ctx.Done()
		})
		testsupport.Await(t, "the run", ready)
		h.Close()
		got, _ := h.Get(job.ID)
		wantState(t, got, jobs.JobInterrupted)
		if got.Items[0].State != jobs.ItemDone || got.Items[0].Result["digest"] != "sha256:1" {
			t.Errorf("the finished item changed: %+v", got.Items[0])
		}
		wantCut(t, got.Items[1])
	})

	t.Run("a run that marks its own items cancelled and skipped", func(t *testing.T) {
		t.Parallel()
		h, stop := stoppableHub(t)
		ready, manager := make(chan struct{}), make(chan struct{})
		job := startJob(t, h, threeItems("u"), parked(ready, manager, running("n1"), func(r *jobs.Reporter) {
			r.Finish("n1", jobs.ItemCancelled, jobs.CodeCancelled, "Cancelled.", nil)
			r.Finish("n2", jobs.ItemSkipped, "not_run", "Not run.", nil)
			// What the run reads back is what it set: items are rewritten only when the job ends.
			if now, ok := h.Get(r.JobID()); !ok || now.Items[0].State != jobs.ItemCancelled || now.Items[1].State != jobs.ItemSkipped {
				t.Errorf("before the job ended its items read %+v, want cancelled and skipped", now.Items)
			}
			r.Finish("n3", jobs.ItemSkipped, "not_run", "Not run.", nil)
		}))
		testsupport.Await(t, "the run", ready)
		_, events, cancel, err := h.Subscribe(context.Background(), job.ID, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer cancel()
		stop.Store(true)
		close(manager)
		last := map[string]jobs.Item{}
		var done *jobs.Job
		for _, ev := range drain(t, events) {
			switch ev.Type {
			case jobs.EventItem:
				last[ev.Item.ID] = *ev.Item
			case jobs.EventDone:
				done = ev.Job
			}
		}
		got := waitFinished(t, h, job.ID)
		wantState(t, got, jobs.JobInterrupted)
		for _, it := range got.Items {
			wantCut(t, it)
			wantCut(t, last[it.ID]) // a watching reader is told of the rewrite before the job is done
		}
		if done == nil || done.State != jobs.JobInterrupted {
			t.Errorf("done event = %+v, want the interrupted job", done)
		}
	})

	t.Run("an item ended by an update counts too", func(t *testing.T) {
		t.Parallel()
		h, stop := stoppableHub(t)
		ready, release := make(chan struct{}), make(chan struct{})
		job := startJob(t, h, twoItems("u"), parked(ready, release, finish("n1", jobs.ItemDone, ""), func(r *jobs.Reporter) {
			r.Update("n2", func(it *jobs.Item) { it.State = jobs.ItemCancelled })
		}))
		testsupport.Await(t, "the run", ready)
		stop.Store(true)
		close(release)
		got := waitFinished(t, h, job.ID)
		wantState(t, got, jobs.JobInterrupted)
		wantCut(t, got.Items[1])
	})

	t.Run("a cancel made while stopping is the stop", func(t *testing.T) {
		t.Parallel()
		h, stop := stoppableHub(t)
		job := startJob(t, h, twoItems("u"), hold(make(chan struct{})))
		stop.Store(true)
		if err := h.Cancel(job.ID); err != nil {
			t.Fatal(err)
		}
		got := waitFinished(t, h, job.ID)
		wantState(t, got, jobs.JobInterrupted)
		for _, it := range got.Items {
			wantCut(t, it)
		}
	})

	t.Run("a person's cancel before the stop stays cancelled", func(t *testing.T) {
		t.Parallel()
		h, stop := stoppableHub(t)
		ready, release := make(chan struct{}), make(chan struct{})
		job := startJob(t, h, twoItems("u"), parked(ready, release, nil, nil))
		testsupport.Await(t, "the run", ready)
		if err := h.Cancel(job.ID); err != nil {
			t.Fatal(err)
		}
		stop.Store(true)
		close(release)
		got := waitFinished(t, h, job.ID)
		wantState(t, got, jobs.JobCancelled)
		for _, it := range got.Items {
			if it.State != jobs.ItemCancelled || it.Code != jobs.CodeCancelled {
				t.Errorf("item %s = %q %q, want cancelled", it.ID, it.State, it.Code)
			}
		}
	})

	t.Run("an item that failed before the stop keeps its code", func(t *testing.T) {
		t.Parallel()
		h, stop := stoppableHub(t)
		ready, release := make(chan struct{}), make(chan struct{})
		job := startJob(t, h, twoItems("u"), parked(ready, release, finish("n1", jobs.ItemFailed, "pull_denied"), nil))
		testsupport.Await(t, "the run", ready)
		stop.Store(true)
		close(release)
		got := waitFinished(t, h, job.ID)
		wantState(t, got, jobs.JobInterrupted)
		if got.Items[0].State != jobs.ItemFailed || got.Items[0].Code != "pull_denied" {
			t.Errorf("the item that failed of its own = %+v, want it as it was", got.Items[0])
		}
		wantCut(t, got.Items[1])
	})

	t.Run("all items done while stopping", func(t *testing.T) {
		t.Parallel()
		h, stop := stoppableHub(t)
		stop.Store(true)
		job := startJob(t, h, twoItems("u"), func(_ context.Context, r *jobs.Reporter) {
			inTurn(finish("n1", jobs.ItemDone, ""), finish("n2", jobs.ItemDone, ""))(r)
		})
		wantState(t, waitFinished(t, h, job.ID), jobs.JobDone)
	})

	t.Run("all items ended before the stop", func(t *testing.T) {
		t.Parallel()
		h, stop := stoppableHub(t)
		ready, release := make(chan struct{}), make(chan struct{})
		before := inTurn(finish("n1", jobs.ItemDone, ""), finish("n2", jobs.ItemFailed, "pull_denied"))
		job := startJob(t, h, twoItems("u"), parked(ready, release, before, nil))
		testsupport.Await(t, "the run", ready)
		stop.Store(true)
		close(release)
		h.Close()
		got, _ := h.Get(job.ID)
		wantState(t, got, jobs.JobPartial)
		if got.Items[1].Code != "pull_denied" {
			t.Errorf("item = %+v, want its own code", got.Items[1])
		}
	})

	t.Run("a job without items that returns while stopping", func(t *testing.T) {
		t.Parallel()
		h, stop := stoppableHub(t)
		ready, release := make(chan struct{}), make(chan struct{})
		job := startJob(t, h, jobs.Spec{Kind: "cert", Owner: "u"}, parked(ready, release, nil, nil))
		testsupport.Await(t, "the run", ready)
		stop.Store(true)
		close(release)
		got := waitFinished(t, h, job.ID)
		wantState(t, got, jobs.JobInterrupted)
		if got.Items == nil || len(got.Items) != 0 {
			t.Errorf("items = %+v, want an empty list", got.Items)
		}
	})

	t.Run("a job without items and no stop", func(t *testing.T) {
		t.Parallel()
		h, _ := stoppableHub(t)
		job := startJob(t, h, jobs.Spec{Kind: "cert", Owner: "u"}, endAtOnce)
		wantState(t, waitFinished(t, h, job.ID), jobs.JobDone)
	})

	t.Run("BeginStop marks the stop and cancels nothing", func(t *testing.T) {
		t.Parallel()
		h := jobs.New(jobs.Options{})
		t.Cleanup(h.Close)
		ready, release := make(chan struct{}), make(chan struct{})
		var live error
		job := startJob(t, h, twoItems("u"), func(ctx context.Context, r *jobs.Reporter) {
			close(ready)
			<-release
			live = ctx.Err()
		})
		testsupport.Await(t, "the run", ready)
		h.BeginStop()
		close(release)
		got := waitFinished(t, h, job.ID)
		if live != nil {
			t.Errorf("BeginStop cancelled the run's context: %v", live)
		}
		wantState(t, got, jobs.JobInterrupted)
		wantCut(t, got.Items[0])
		wantCut(t, got.Items[1])
	})

	t.Run("a person's cancel before Close", func(t *testing.T) {
		t.Parallel()
		h := jobs.New(jobs.Options{})
		t.Cleanup(h.Close)
		ready, release := make(chan struct{}), make(chan struct{})
		job := startJob(t, h, twoItems("u"), parked(ready, release, nil, nil))
		testsupport.Await(t, "the run", ready)
		if err := h.Cancel(job.ID); err != nil {
			t.Fatal(err)
		}
		h.BeginStop()
		close(release)
		h.Close()
		got, _ := h.Get(job.ID)
		wantState(t, got, jobs.JobCancelled)
	})

	t.Run("no stop, every state as before", func(t *testing.T) {
		t.Parallel()
		h := jobs.New(jobs.Options{})
		t.Cleanup(h.Close)

		cancelled := startJob(t, h, twoItems("u"), hold(make(chan struct{})))
		if err := h.Cancel(cancelled.ID); err != nil {
			t.Fatal(err)
		}
		wantState(t, waitFinished(t, h, cancelled.ID), jobs.JobCancelled)

		byItself := startJob(t, h, twoItems("u"), func(_ context.Context, r *jobs.Reporter) {
			inTurn(finish("n1", jobs.ItemCancelled, jobs.CodeCancelled), finish("n2", jobs.ItemSkipped, "not_run"))(r)
		})
		got := waitFinished(t, h, byItself.ID)
		wantState(t, got, jobs.JobCancelled)
		if got.Items[0].State != jobs.ItemCancelled || got.Items[1].State != jobs.ItemSkipped {
			t.Errorf("items = %+v, want them as the run set them", got.Items)
		}

		early := startJob(t, h, twoItems("u"), func(_ context.Context, r *jobs.Reporter) { finish("n1", jobs.ItemDone, "")(r) })
		got = waitFinished(t, h, early.ID)
		wantState(t, got, jobs.JobPartial)
		if got.Items[1].Message != "The job ended before this step finished." {
			t.Errorf("message = %q, want the one of a run that returned early", got.Items[1].Message)
		}
	})
}
