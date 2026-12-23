// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package jobs_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// fakeStore is a Persister that records what it is told. Each call asks the hub for the job first, which hangs if the hub
// holds its lock while it calls.
type fakeStore struct {
	t   *testing.T
	hub *jobs.Hub
	// startErr and endErr are what Started and Ended answer.
	startErr, endErr error
	// hold, when not nil, is what Ended waits for before it answers.
	hold chan struct{}

	mu             sync.Mutex
	calls          []string
	started, ended []jobs.Job
}

func (s *fakeStore) askHub(id string) {
	got := make(chan bool, 1)
	go func() {
		_, ok := s.hub.Get(id)
		got <- ok
	}()
	if !testsupport.Await(s.t, "the hub's answer from inside the Persister", got) {
		s.t.Errorf("the hub does not have job %s while it is being recorded", id)
	}
}

func (s *fakeStore) note(call string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, call)
}

func (s *fakeStore) Started(_ context.Context, job jobs.Job) error {
	s.askHub(job.ID)
	s.note("started")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.started = append(s.started, job)
	return s.startErr
}

func (s *fakeStore) Ended(_ context.Context, job jobs.Job) error {
	s.askHub(job.ID)
	if s.hold != nil {
		<-s.hold
	}
	s.note("ended")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ended = append(s.ended, job)
	return s.endErr
}

func (s *fakeStore) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

// storedHub is a hub with the fake as its Persister, on a clock the test moves.
func storedHub(t *testing.T, s *fakeStore, o jobs.Options) (*jobs.Hub, func(time.Duration)) {
	t.Helper()
	var mu sync.Mutex
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	o.Now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	o.Store = s
	h := jobs.New(o)
	s.t, s.hub = t, h
	t.Cleanup(h.Close)
	return h, func(d time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(d)
	}
}

func endAtOnce(context.Context, *jobs.Reporter) {}

// One write at the start, before the run, and one at the end, whatever the job does in between (D-01).
func TestStartAndEndAreRecordedOnce(t *testing.T) {
	t.Parallel()
	s := &fakeStore{}
	h, _ := storedHub(t, s, jobs.Options{Coalesce: time.Nanosecond})
	job, err := h.Start(twoItems("user:a"), func(_ context.Context, r *jobs.Reporter) {
		s.note("run")
		r.Update("n1", func(it *jobs.Item) { it.State = jobs.ItemRunning })
		for range 5 {
			r.Update("n1", func(it *jobs.Item) { it.Current++ })
		}
		r.Output("one line")
		r.Add(jobs.ItemSpec{ID: "n3", Label: "node three"})
		r.Finish("n1", jobs.ItemDone, "", "", nil)
		r.Finish("n2", jobs.ItemDone, "", "", nil)
		r.Finish("n3", jobs.ItemDone, "", "", nil)
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Wait(testsupport.Context(t), job.ID); err != nil {
		t.Fatal(err)
	}
	h.Close()
	if got, want := s.seen(), []string{"started", "run", "ended"}; !slices.Equal(got, want) {
		t.Fatalf("calls = %v, want %v", got, want)
	}
	if st := s.started[0]; st.ID != job.ID || st.State != jobs.JobRunning || !st.FinishedAt.IsZero() || len(st.Items) != 2 {
		t.Errorf("Started was told %+v, want the job as it starts", st)
	}
	if en := s.ended[0]; en.ID != job.ID || en.State != jobs.JobDone || en.FinishedAt.IsZero() || len(en.Items) != 3 {
		t.Errorf("Ended was told %+v, want the job done with its three items", en)
	}
}

// A job without items ends on a path of its own, and is recorded there too.
func TestEndOfAJobWithoutItemsIsRecorded(t *testing.T) {
	t.Parallel()
	s := &fakeStore{}
	h, _ := storedHub(t, s, jobs.Options{})
	job, err := h.Start(jobs.Spec{Kind: "pull", Owner: "user:a"}, endAtOnce)
	if err != nil {
		t.Fatal(err)
	}
	// It has ended before the hub closes: a job that returns while it closes is interrupted.
	if _, err := h.Wait(testsupport.Context(t), job.ID); err != nil {
		t.Fatal(err)
	}
	h.Close()
	if got, want := s.seen(), []string{"started", "ended"}; !slices.Equal(got, want) {
		t.Fatalf("calls = %v, want %v", got, want)
	}
	if en := s.ended[0]; en.State != jobs.JobDone || en.Items == nil || len(en.Items) != 0 {
		t.Errorf("Ended was told %+v, want done with an empty list of items", en)
	}
}

// A start that cannot be recorded does not stop the job.
func TestStartThatIsNotRecordedStillRuns(t *testing.T) {
	t.Parallel()
	s := &fakeStore{startErr: errors.New("database is locked")}
	h, _ := storedHub(t, s, jobs.Options{})
	ran := make(chan struct{})
	job, err := h.Start(twoItems("user:a"), func(context.Context, *jobs.Reporter) { close(ran) })
	if err != nil {
		t.Fatalf("Start = %v, want the job to start", err)
	}
	testsupport.Await(t, "the run", ran)
	if _, err := h.Wait(testsupport.Context(t), job.ID); err != nil {
		t.Fatal(err)
	}
}

// The hub keeps a finished job until its end has been written: it is neither swept after its retention nor evicted for room
// before that.
func TestEndIsKeptInTheHubUntilItIsRecorded(t *testing.T) {
	t.Parallel()
	s := &fakeStore{hold: make(chan struct{})}
	h, advance := storedHub(t, s, jobs.Options{Retention: time.Minute, MaxRetained: 1})
	var once sync.Once
	release := func() { once.Do(func() { close(s.hold) }) }
	t.Cleanup(release) // before the hub's Close: a failed test must not leave the writer waiting

	job, err := h.Start(twoItems("user:a"), endAtOnce)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Wait(testsupport.Context(t), job.ID); err != nil {
		t.Fatal(err)
	}
	advance(time.Hour)
	if _, ok := h.Get(job.ID); !ok {
		t.Fatal("swept before its end was written")
	}
	release2 := make(chan struct{})
	other, err := h.Start(twoItems("user:a"), hold(release2))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := h.Get(job.ID); !ok {
		t.Fatal("evicted before its end was written")
	}
	release()
	h.AwaitEnds()
	if _, ok := h.Get(job.ID); ok {
		t.Error("still held an hour after it ended and after its end was written")
	}
	close(release2)
	if _, err := h.Wait(testsupport.Context(t), other.ID); err != nil {
		t.Fatal(err)
	}
}

// A job whose end cannot be written stays, so that something still answers for it.
func TestEndThatIsNotRecordedKeepsTheJob(t *testing.T) {
	t.Parallel()
	s := &fakeStore{endErr: errors.New("disk full")}
	h, advance := storedHub(t, s, jobs.Options{Retention: time.Minute})
	job, err := h.Start(twoItems("user:a"), endAtOnce)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Wait(testsupport.Context(t), job.ID); err != nil {
		t.Fatal(err)
	}
	h.AwaitEnds()
	advance(time.Hour)
	if _, ok := h.Get(job.ID); !ok {
		t.Fatal("swept although its end was never written")
	}
}

// The ends of several jobs are written one after the other, and Close waits for all of them.
func TestEndsOfSeveralJobsAreAllRecordedByClose(t *testing.T) {
	t.Parallel()
	s := &fakeStore{}
	h, _ := storedHub(t, s, jobs.Options{})
	var want []string
	for range 4 {
		job, err := h.Start(twoItems("user:a"), endAtOnce)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.Wait(testsupport.Context(t), job.ID); err != nil {
			t.Fatal(err)
		}
		want = append(want, job.ID)
	}
	h.Close()
	var got []string
	for _, j := range s.ended {
		got = append(got, j.ID)
	}
	if !slices.Equal(got, want) {
		t.Errorf("ended = %v, want %v", got, want)
	}
}
