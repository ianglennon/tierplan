// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package jobs_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The hold of job starts (SELF-08, D-10, D-11, D-54): between the readiness check of an update of TierPlan and the closing
// of the server no job begins, and a start that is refused leaves the server as it was.

func TestHoldStarts(t *testing.T) {
	t.Parallel()
	store := &fakeStore{}
	h, _ := storedHub(t, store, jobs.Options{MaxRunningPerUser: 2, MaxRunningPerToken: 1})
	release := make(chan struct{})
	running, err := h.Start(twoItems("user:a"), hold(release))
	if err != nil {
		t.Fatal(err)
	}
	cancelled, err := h.Start(twoItems("user:b"), hold(make(chan struct{})))
	if err != nil {
		t.Fatal(err)
	}

	h.HoldStarts()

	ran := make(chan struct{}, 8)
	refused := func(context.Context, *jobs.Reporter) { ran <- struct{}{} }
	if job, err := h.Start(twoItems("user:a"), refused); !errors.Is(err, jobs.ErrHeld) || job.ID != "" {
		t.Errorf("Start while held = %+v, %v; want jobs.ErrHeld and no job", job, err)
	}
	// A request is answered the same, and nothing is noted on it.
	req := &jobs.Request{TokenID: "tok-1"}
	if _, err := h.StartFor(jobs.WithRequest(testsupport.Context(t), req), twoItems("user:c"), refused); !errors.Is(err, jobs.ErrHeld) {
		t.Errorf("StartFor while held = %v, want jobs.ErrHeld", err)
	}
	if ids := req.JobIDs(); len(ids) != 0 || req.NotRecorded() {
		t.Errorf("the request holds jobs %v, not recorded %v; want neither", ids, req.NotRecorded())
	}
	if n := len(h.List(nil)); n != 2 {
		t.Errorf("the hub holds %d jobs, want the two that ran before the hold", n)
	}
	if got, want := store.seen(), []string{"started", "started"}; !slices.Equal(got, want) {
		t.Errorf("the writes = %v, want the two starts before the hold and no row for a refused one", got)
	}

	// What runs goes on: it can be cancelled, and ends as usual.
	if err := h.Cancel(cancelled.ID); err != nil {
		t.Fatalf("Cancel while held: %v", err)
	}
	if got := waitFinished(t, h, cancelled.ID); got.State != jobs.JobCancelled {
		t.Errorf("the cancelled job = %s, want %s", got.State, jobs.JobCancelled)
	}
	if got, ok := h.Get(running.ID); !ok || got.State != jobs.JobRunning {
		t.Errorf("the other job = %+v %v, want it still running", got, ok)
	}
	close(release)
	if got := waitFinished(t, h, running.ID); got.State == jobs.JobInterrupted {
		t.Errorf("a job that ended while starts were held reads %s, want its own end", got.State)
	}
	if len(ran) != 0 {
		t.Errorf("%d refused runs were run", len(ran))
	}

	// A refused start takes no place from the limit of its owner or its token.
	h.ReleaseStarts()
	still := make(chan struct{})
	t.Cleanup(func() { close(still) })
	for i := range 2 {
		if _, err := h.Start(twoItems("user:a"), hold(still)); err != nil {
			t.Fatalf("job %d of the owner after the hold: %v", i+1, err)
		}
	}
	if _, err := h.StartFor(jobs.WithRequest(testsupport.Context(t), req), twoItems("user:c"), hold(still)); err != nil {
		t.Errorf("the token's first job after the hold: %v", err)
	}
}

func TestReleaseStarts(t *testing.T) {
	t.Parallel()
	h := jobs.New(jobs.Options{})
	t.Cleanup(h.Close)
	start := func(what string) {
		t.Helper()
		job, err := h.Start(twoItems("user:a"), endAtOnce)
		if err != nil {
			t.Fatalf("Start %s: %v", what, err)
		}
		waitFinished(t, h, job.ID)
	}

	h.ReleaseStarts() // without a hold
	start("after a release without a hold")

	h.HoldStarts()
	h.HoldStarts()
	if _, err := h.Start(twoItems("user:a"), endAtOnce); !errors.Is(err, jobs.ErrHeld) {
		t.Fatalf("Start while held = %v, want jobs.ErrHeld", err)
	}
	// Holds are not counted: one release lifts them, and a second changes nothing.
	h.ReleaseStarts()
	start("after the release")
	h.ReleaseStarts()
	start("after a second release")
}

// Starts that race the hold: each one is in the list the hub gives once HoldStarts has returned, or is refused.
func TestHoldStartsAtOnce(t *testing.T) {
	t.Parallel()
	const before, racing = 3, 100
	h := jobs.New(jobs.Options{MaxRunningPerUser: before + racing})
	t.Cleanup(h.Close)
	release := make(chan struct{})
	defer close(release)
	for i := range before {
		if _, err := h.Start(twoItems("user:a"), hold(release)); err != nil {
			t.Fatalf("job %d before the hold: %v", i+1, err)
		}
	}

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		started []string
		refused []error
	)
	begin := make(chan struct{})
	for range racing {
		wg.Go(func() {
			<-begin
			job, err := h.Start(twoItems("user:a"), hold(release))
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				refused = append(refused, err)
				return
			}
			started = append(started, job.ID)
		})
	}
	close(begin)
	h.HoldStarts()
	listed := map[string]bool{}
	for _, job := range h.List(nil) {
		listed[job.ID] = true
	}
	wg.Wait()

	for _, id := range started {
		if !listed[id] {
			t.Errorf("job %s began and is not in the list taken once HoldStarts had returned", id)
		}
	}
	for _, err := range refused {
		if !errors.Is(err, jobs.ErrHeld) {
			t.Errorf("a refused start = %v, want jobs.ErrHeld", err)
		}
	}
	if got, want := len(listed), before+len(started); got != want {
		t.Errorf("the list holds %d jobs, want %d", got, want)
	}
	if n := len(h.List(nil)); n != len(listed) {
		t.Errorf("the hub holds %d jobs after every start returned, want the %d listed", n, len(listed))
	}
	// And once it has returned, nothing starts.
	if _, err := h.Start(twoItems("user:b"), endAtOnce); !errors.Is(err, jobs.ErrHeld) {
		t.Errorf("Start after HoldStarts returned = %v, want jobs.ErrHeld", err)
	}
}

func TestHoldStartsAndClose(t *testing.T) {
	t.Parallel()
	h := jobs.New(jobs.Options{})
	h.HoldStarts()
	h.Close()
	for _, step := range []struct {
		name string
		do   func()
	}{
		{"closed while held", func() {}},
		{"released after the close", h.ReleaseStarts},
		{"held after the close", h.HoldStarts},
	} {
		step.do()
		if _, err := h.Start(twoItems("user:a"), endAtOnce); !errors.Is(err, jobs.ErrHubClosed) {
			t.Errorf("Start, %s = %v, want jobs.ErrHubClosed", step.name, err)
		}
	}
}
