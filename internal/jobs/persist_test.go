// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package jobs_test

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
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
	testsupport.Await(t, "the end to be written", h.EndsWritten())
	if _, ok := h.Get(job.ID); ok {
		t.Error("still held an hour after it ended and after its end was written")
	}
	close(release2)
	if _, err := h.Wait(testsupport.Context(t), other.ID); err != nil {
		t.Fatal(err)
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

// retryRig is a hub whose end writes and whose waits are each handed to the test: an end write is answered when the test
// answers it, and a wait is over when the test fires it. Nothing is left to a clock.
type retryRig struct {
	h     *jobs.Hub
	ends  chan endCall
	waits chan askedWait
	logs  *logBuffer
	// over is closed when the test is: from then on writes succeed and waits are over at once, so that the hub can close.
	over    chan struct{}
	advance func(time.Duration)
}

type endCall struct {
	ctx    context.Context
	job    jobs.Job
	answer chan<- error
}

type askedWait struct {
	d    time.Duration
	fire chan<- time.Time
}

type logBuffer struct {
	mu   sync.Mutex
	text strings.Builder
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.Write(p)
}

// lines are the logged lines of one level.
func (b *logBuffer) lines(level string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for line := range strings.Lines(b.text.String()) {
		if strings.Contains(line, "level="+level) {
			out = append(out, line)
		}
	}
	return out
}

func (g *retryRig) Started(context.Context, jobs.Job) error { return nil }

func (g *retryRig) Ended(ctx context.Context, job jobs.Job) error {
	answer := make(chan error, 1)
	select {
	case g.ends <- endCall{ctx: ctx, job: job, answer: answer}:
	case <-g.over:
		return nil
	}
	select {
	case err := <-answer:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-g.over:
		return nil
	}
}

func (g *retryRig) after(d time.Duration) <-chan time.Time {
	fire := make(chan time.Time, 1)
	select {
	case g.waits <- askedWait{d: d, fire: fire}:
	case <-g.over:
		fire <- time.Time{}
	}
	return fire
}

func newRetryRig(t *testing.T, o jobs.Options) *retryRig {
	t.Helper()
	g := &retryRig{ends: make(chan endCall), waits: make(chan askedWait), logs: &logBuffer{}, over: make(chan struct{})}
	var mu sync.Mutex
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	o.Now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	g.advance = func(d time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(d)
	}
	o.Store = g
	g.h = jobs.New(o)
	g.h.SetAfter(g.after)
	g.h.SetLogger(slog.New(slog.NewTextHandler(g.logs, nil)))
	t.Cleanup(func() {
		close(g.over)
		g.h.Close()
	})
	return g
}

// endedJob starts a job whose first item is done with a result and whose second failed, and waits for its end.
func (g *retryRig) endedJob(t *testing.T) jobs.Job {
	t.Helper()
	job := startJob(t, g.h, twoItems("user:a"), func(_ context.Context, r *jobs.Reporter) {
		r.Finish("n1", jobs.ItemDone, "", "", map[string]string{"digest": "sha256:item-text"})
		r.Finish("n2", jobs.ItemFailed, "pull_denied", "Denied item-text.", nil)
	})
	return waitFinished(t, g.h, job.ID)
}

// write takes the next end write and checks whose it is.
func (g *retryRig) write(t *testing.T, id string) endCall {
	t.Helper()
	call := testsupport.Await(t, "an end write", g.ends)
	if call.job.ID != id {
		t.Fatalf("the end of job %s is being written, want that of %s", call.job.ID, id)
	}
	return call
}

// wait takes the next wait asked for and checks how long it is.
func (g *retryRig) wait(t *testing.T, d time.Duration) askedWait {
	t.Helper()
	w := testsupport.Await(t, "a wait of "+d.String(), g.waits)
	if w.d != d {
		t.Fatalf("a wait of %s was asked for, want %s", w.d, d)
	}
	return w
}

// fail answers the next end write with an error and returns the wait that follows.
func (g *retryRig) fail(t *testing.T, id string, d time.Duration) askedWait {
	t.Helper()
	g.write(t, id).answer <- errors.New("database is locked")
	return g.wait(t, d)
}

func (g *retryRig) held(id string) bool {
	_, ok := g.h.Get(id)
	return ok
}

func (g *retryRig) written(t *testing.T) {
	t.Helper()
	testsupport.Await(t, "every end to be written", g.h.EndsWritten())
}

// close closes the hub on a goroutine of its own, as the test has to answer it, and returns the channel closed once it has.
func (g *retryRig) close() <-chan struct{} {
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		g.h.Close()
	}()
	return closed
}

// An end write that fails is tried again until it succeeds (D-08). Each failure is logged with the job and nothing of its
// items, and the hub keeps its copy until the row is written.
func TestEndWriteIsRetried(t *testing.T) {
	t.Parallel()
	g := newRetryRig(t, jobs.Options{Retention: time.Minute})
	job := g.endedJob(t)

	g.fail(t, job.ID, 100*time.Millisecond).fire <- time.Time{}
	g.fail(t, job.ID, 500*time.Millisecond).fire <- time.Time{}
	third := g.write(t, job.ID)
	g.advance(time.Hour)
	if !g.held(job.ID) {
		t.Fatal("swept while its end was still to be written")
	}
	if third.job.State != jobs.JobPartial || third.job.Items[0].Result["digest"] != "sha256:item-text" {
		t.Errorf("the third try was given %+v, want the job as it ended", third.job)
	}
	third.answer <- nil
	g.written(t)
	if g.held(job.ID) {
		t.Error("still held an hour after it ended and after its end was written")
	}

	warnings := g.logs.lines("WARN")
	if len(warnings) != 2 {
		t.Fatalf("warnings = %q, want one for each of the two failures", warnings)
	}
	for _, line := range warnings {
		if !strings.Contains(line, "job="+job.ID) || !strings.Contains(line, "kind=pull") || !strings.Contains(line, "database is locked") {
			t.Errorf("warning %q does not name the job, its kind and the error", line)
		}
		if strings.Contains(line, "item-text") || strings.Contains(line, "node one") {
			t.Errorf("warning %q holds text of an item", line)
		}
	}
}

// The waits grow to 30 seconds and stay there, and the next job starts at the shortest again.
func TestEndWriteWaitsLongerEachTime(t *testing.T) {
	t.Parallel()
	g := newRetryRig(t, jobs.Options{})
	first := g.endedJob(t)
	for _, d := range []time.Duration{100 * time.Millisecond, 500 * time.Millisecond, 2 * time.Second, 10 * time.Second, 30 * time.Second, 30 * time.Second} {
		g.fail(t, first.ID, d).fire <- time.Time{}
	}
	g.write(t, first.ID).answer <- nil
	g.written(t)
	second := g.endedJob(t)
	g.fail(t, second.ID, 100*time.Millisecond).fire <- time.Time{}
	g.write(t, second.ID).answer <- nil
	g.written(t)
}

// While the end of a job cannot be written the hub goes on answering for it, and for one that ends meanwhile, which is
// written in its turn: neither is swept after its retention or evicted for room.
func TestEndWriteKeepsTheHubCopy(t *testing.T) {
	t.Parallel()
	g := newRetryRig(t, jobs.Options{Retention: time.Minute, MaxRetained: 1})
	first := g.endedJob(t)
	wait := g.fail(t, first.ID, 100*time.Millisecond)
	second := g.endedJob(t)
	g.advance(time.Hour)
	if !g.held(first.ID) || !g.held(second.ID) {
		t.Fatalf("held: first %v, second %v; want both kept until written", g.held(first.ID), g.held(second.ID))
	}
	wait.fire <- time.Time{}
	g.write(t, first.ID).answer <- nil
	g.write(t, second.ID).answer <- nil
	g.written(t)
	if g.held(first.ID) || g.held(second.ID) {
		t.Errorf("held: first %v, second %v; want both forgotten once written", g.held(first.ID), g.held(second.ID))
	}
}

// Close writes every end that is waiting before it returns, and does not sit out the wait a failed write is in.
func TestCloseDrainsTheEndWrites(t *testing.T) {
	t.Parallel()
	t.Run("a healthy store", func(t *testing.T) {
		t.Parallel()
		g := newRetryRig(t, jobs.Options{})
		first, second := g.endedJob(t), g.endedJob(t)
		call := g.write(t, first.ID)
		closed := g.close()
		g.wait(t, 5*time.Second) // the limit of the whole drain, which is not reached
		select {
		case <-closed:
			t.Fatal("Close returned with ends still to be written")
		default:
		}
		call.answer <- nil
		g.write(t, second.ID).answer <- nil
		testsupport.Await(t, "Close", closed)
		if errs := g.logs.lines("ERROR"); len(errs) != 0 {
			t.Errorf("errors = %q, want none", errs)
		}
	})
	t.Run("a write waiting for its next try", func(t *testing.T) {
		t.Parallel()
		g := newRetryRig(t, jobs.Options{})
		job := g.endedJob(t)
		g.fail(t, job.ID, 100*time.Millisecond).fire <- time.Time{}
		g.fail(t, job.ID, 500*time.Millisecond) // and this wait is never fired
		closed := g.close()
		g.wait(t, 5*time.Second)
		// Close cut the wait short, and the waits start again from the shortest.
		g.fail(t, job.ID, 100*time.Millisecond).fire <- time.Time{}
		g.write(t, job.ID).answer <- nil
		testsupport.Await(t, "Close", closed)
	})
}

// A store that takes no write holds up Close for the drain limit and no longer, and Close says how much was lost.
func TestCloseGivesUpOnADeadStore(t *testing.T) {
	t.Parallel()
	t.Run("every write fails", func(t *testing.T) {
		t.Parallel()
		g := newRetryRig(t, jobs.Options{})
		first := g.endedJob(t)
		g.endedJob(t)
		g.fail(t, first.ID, 100*time.Millisecond)
		closed := g.close()
		limit := g.wait(t, 5*time.Second)
		g.fail(t, first.ID, 100*time.Millisecond)
		limit.fire <- time.Time{}
		testsupport.Await(t, "Close", closed)
		g.written(t) // the writer has given up
		errs := g.logs.lines("ERROR")
		if len(errs) != 1 || !strings.Contains(errs[0], "jobs=2") {
			t.Errorf("errors = %q, want one that counts two jobs", errs)
		}
		// Closing again, as the server may, neither waits nor asks for another limit.
		testsupport.Await(t, "the second Close", g.close())
	})
	t.Run("a write that never answers", func(t *testing.T) {
		t.Parallel()
		g := newRetryRig(t, jobs.Options{})
		job := g.endedJob(t)
		call := g.write(t, job.ID)
		closed := g.close()
		g.wait(t, 5*time.Second).fire <- time.Time{}
		testsupport.Await(t, "Close", closed)
		testsupport.Await(t, "the end of the write's context", call.ctx.Done())
		g.written(t)
		if errs := g.logs.lines("ERROR"); len(errs) != 1 || !strings.Contains(errs[0], "jobs=1") {
			t.Errorf("errors = %q, want one that counts one job", errs)
		}
	})
}
