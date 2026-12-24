// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package jobs_test

import (
	"context"
	"encoding/json"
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

// asToken is the context of a request the token sent, and what the hub knows of it. An empty ID is a session's request.
func asToken(id string) (context.Context, *jobs.Request) {
	req := &jobs.Request{TokenID: id}
	return jobs.WithRequest(context.Background(), req), req
}

// parkedRuns is a hub and runs that stay running until the test ends them.
type parkedRuns struct {
	t *testing.T
	h *jobs.Hub
}

func newParkedRuns(t *testing.T, o jobs.Options) parkedRuns {
	t.Helper()
	h := jobs.New(o)
	t.Cleanup(h.Close)
	return parkedRuns{t: t, h: h}
}

// start starts one parked job for the request of ctx, and returns it with what ends it.
func (p parkedRuns) start(ctx context.Context) (jobs.Job, func(), error) {
	release := make(chan struct{})
	job, err := p.h.StartFor(ctx, twoItems("user:a"), hold(release))
	return job, sync.OnceFunc(func() { close(release) }), err
}

// parkedJob is a running job of parkedRuns and what ends it.
type parkedJob struct {
	id  string
	end func()
}

// mustStart starts n parked jobs, each for a request of its own of that token, as n HTTP requests would.
func (p parkedRuns) mustStart(tokenID string, n int) []parkedJob {
	p.t.Helper()
	var started []parkedJob
	for i := range n {
		ctx, _ := asToken(tokenID)
		job, end, err := p.start(ctx)
		if err != nil {
			p.t.Fatalf("start %d of token %q: %v", i+1, tokenID, err)
		}
		started = append(started, parkedJob{id: job.ID, end: end})
	}
	return started
}

// wantRefused starts one more job for the token and checks which cap refused it.
func (p parkedRuns) wantRefused(tokenID string, byToken bool) {
	p.t.Helper()
	ctx, req := asToken(tokenID)
	_, _, err := p.start(ctx)
	if !errors.Is(err, jobs.ErrTooMany) {
		p.t.Fatalf("a start of token %q = %v, want ErrTooMany", tokenID, err)
	}
	if got := errors.Is(err, jobs.ErrTooManyForToken); got != byToken {
		p.t.Errorf("a start of token %q = %v: the token's cap %v, want %v", tokenID, err, got, byToken)
	}
	if req.TokenCapped() != byToken {
		p.t.Errorf("a start of token %q: the request says token capped %v, want %v", tokenID, req.TokenCapped(), byToken)
	}
	if ids := req.JobIDs(); len(ids) != 0 {
		p.t.Errorf("a refused start of token %q names the jobs %v", tokenID, ids)
	}
}

// A token holds three of its owner's five slots at most, and its owner keeps the other two (D-22).
func TestStartForCapsATokenAtThree(t *testing.T) {
	t.Parallel()
	p := newParkedRuns(t, jobs.Options{})
	p.mustStart("tok-1", 2)
	p.mustStart("tok-1", 1) // the third, with two running
	p.wantRefused("tok-1", true)

	// The owner's session starts the fourth and the fifth, and is refused the sixth by the owner's cap.
	p.mustStart("", 2)
	p.wantRefused("", false)
	if n := len(p.h.List(nil)); n != jobs.DefaultMaxRunningPerUser {
		t.Errorf("the hub holds %d jobs, want %d", n, jobs.DefaultMaxRunningPerUser)
	}
}

// Every job of the owner counts toward the owner's five, a token's included, and a caller at both caps is told about its
// token's (D-22, D-24, D-25).
func TestStartForCountsATokensJobsTowardItsOwner(t *testing.T) {
	t.Parallel()
	p := newParkedRuns(t, jobs.Options{})
	p.mustStart("tok-a", 3)
	p.mustStart("tok-b", 2)
	p.wantRefused("tok-a", true)  // at its own cap, and the owner at five
	p.wantRefused("tok-b", false) // two of its own, and the owner at five
	p.wantRefused("", false)
}

func TestStartForFreesTheTokensSlotAsAJobEnds(t *testing.T) {
	t.Parallel()
	p := newParkedRuns(t, jobs.Options{})
	started := p.mustStart("tok-1", 3)
	p.wantRefused("tok-1", true)

	// One job ends by itself and one is cancelled: both slots are free as soon as the jobs have ended.
	started[0].end()
	if err := p.h.Cancel(started[1].id); err != nil {
		t.Fatal(err)
	}
	for _, j := range started[:2] {
		if _, err := p.h.Wait(testsupport.Context(t), j.id); err != nil {
			t.Fatal(err)
		}
	}
	p.mustStart("tok-1", 2)
	p.wantRefused("tok-1", true)
}

// Only a request with a token meets the token's cap: a start of the system and a session's start are held by the owner's
// alone, and their jobs name no token.
func TestStartForWithoutATokenMeetsOnlyTheOwnersCap(t *testing.T) {
	t.Parallel()
	p := newParkedRuns(t, jobs.Options{MaxRunningPerToken: 1})
	p.mustStart("tok-1", 1)
	p.wantRefused("tok-1", true) // the option is the cap

	session, req := asToken("")
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	for name, start := range map[string]func() (jobs.Job, error){
		"Start":                      func() (jobs.Job, error) { return p.h.Start(twoItems("user:a"), hold(release)) },
		"StartFor without a Request": func() (jobs.Job, error) { return p.h.StartFor(context.Background(), twoItems("user:a"), hold(release)) },
		"StartFor for a session":     func() (jobs.Job, error) { return p.h.StartFor(session, twoItems("user:a"), hold(release)) },
		"StartFor again, a session":  func() (jobs.Job, error) { return p.h.StartFor(session, twoItems("user:a"), hold(release)) },
	} {
		job, err := start()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if job.TokenID != "" {
			t.Errorf("%s: the job names the token %q, want none", name, job.TokenID)
		}
	}
	if req.TokenCapped() || len(req.JobIDs()) != 2 {
		t.Errorf("the session's request: token capped %v, jobs %v; want not capped and its two jobs", req.TokenCapped(), req.JobIDs())
	}
	if _, err := p.h.Start(twoItems("user:a"), hold(release)); !errors.Is(err, jobs.ErrTooMany) || errors.Is(err, jobs.ErrTooManyForToken) {
		t.Errorf("the owner's sixth = %v, want the owner's ErrTooMany", err)
	}
}

// Starts that arrive together are counted under the hub's lock: exactly three of one token get in.
func TestStartForCapHoldsUnderStartsAtOnce(t *testing.T) {
	t.Parallel()
	p := newParkedRuns(t, jobs.Options{MaxRunningPerUser: 100})
	_, req := asToken("tok-1")
	ctx := jobs.WithRequest(context.Background(), req) // one request, as a fleet run starts several jobs
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	const tries = 20
	errs := make(chan error, tries)
	for range tries {
		go func() {
			_, err := p.h.StartFor(ctx, twoItems("user:a"), hold(release))
			errs <- err
		}()
	}
	var ok int
	for range tries {
		if err := testsupport.Await(t, "a start", errs); err == nil {
			ok++
		} else if !errors.Is(err, jobs.ErrTooManyForToken) {
			t.Errorf("a start = %v, want the token's cap", err)
		}
	}
	if ok != jobs.DefaultMaxRunningPerToken || len(req.JobIDs()) != ok || !req.TokenCapped() {
		t.Errorf("%d started, the request names %v and says capped %v; want %d, their IDs and true",
			ok, req.JobIDs(), req.TokenCapped(), jobs.DefaultMaxRunningPerToken)
	}
}

// The job keeps the token's ID and nothing else of the request: its JSON has no token, its run gets a context that carries
// no Request, and a client that leaves does not cancel it.
func TestStartForGivesTheRunNothingOfTheRequest(t *testing.T) {
	t.Parallel()
	h := jobs.New(jobs.Options{})
	t.Cleanup(h.Close)
	req := &jobs.Request{TokenID: "SENTINEL-token"}
	caller, leave := context.WithCancel(jobs.WithRequest(context.Background(), req))
	defer leave()
	if got := jobs.RequestFrom(caller); got != req {
		t.Fatalf("RequestFrom = %p, want the request that was set", got)
	}

	release := make(chan struct{})
	ran := make(chan context.Context, 1)
	job, err := h.StartFor(caller, twoItems("user:a"), func(ctx context.Context, r *jobs.Reporter) {
		ran <- ctx
		if gate(ctx, release) {
			r.Finish("n1", jobs.ItemDone, "", "", nil)
			r.Finish("n2", jobs.ItemDone, "", "", nil)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	runCtx := testsupport.Await(t, "the run", ran)
	if got := jobs.RequestFrom(runCtx); got != nil {
		t.Errorf("the run's context carries the request of %q", got.TokenID)
	}
	leave()
	if err := runCtx.Err(); err != nil {
		t.Errorf("the run's context ended with the caller's: %v", err)
	}

	got, ok := h.Get(job.ID)
	if !ok || got.TokenID != "SENTINEL-token" || job.TokenID != "SENTINEL-token" {
		t.Errorf("token ID = %q from Start and %q from Get, want the request's", job.TokenID, got.TokenID)
	}
	if ids := req.JobIDs(); !slices.Equal(ids, []string{job.ID}) {
		t.Errorf("the request names %v, want %v", ids, job.ID)
	} else {
		ids[0] = "changed"
		if req.JobIDs()[0] != job.ID {
			t.Error("JobIDs hands out its own slice")
		}
	}
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if s := string(b); strings.Contains(s, "SENTINEL") || strings.Contains(strings.ToLower(s), "tokenid") {
		t.Errorf("the JSON of a job holds its token: %s", s)
	}
	close(release)
	ended, err := h.Wait(testsupport.Context(t), job.ID)
	if err != nil || ended.State != jobs.JobDone {
		t.Errorf("the job ended %q (%v), want done", ended.State, err)
	}
}

// logged is a hub's logger that the test reads.
func logged(h *jobs.Hub) *logBuffer {
	logs := &logBuffer{}
	h.SetLogger(slog.New(slog.NewTextHandler(logs, nil)))
	return logs
}

// A start that a request asked for is refused when its row cannot be written, with or without a token: nothing runs,
// nothing is left of the job, and its slot is free (D-08).
func TestStartForNotRecordedIsRefused(t *testing.T) {
	t.Parallel()
	for name, tokenID := range map[string]string{"a token's": "tok-1", "a session's": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cause := errors.New("database is locked")
			s := &fakeStore{startErr: cause}
			h, _ := storedHub(t, s, jobs.Options{MaxRunningPerUser: 1, MaxRunningPerToken: 1})
			logs := logged(h)
			ctx, req := asToken(tokenID)
			ran := make(chan struct{}, 2)
			run := func(context.Context, *jobs.Reporter) { ran <- struct{}{} }

			job, err := h.StartFor(ctx, twoItems("user:a"), run)
			if !errors.Is(err, jobs.ErrNotRecorded) || !errors.Is(err, cause) || errors.Is(err, jobs.ErrTooMany) {
				t.Fatalf("StartFor = %v, want ErrNotRecorded with its cause", err)
			}
			if job.ID != "" {
				t.Errorf("a refused start returned the job %s", job.ID)
			}
			id := s.started[0].ID
			if _, ok := h.Get(id); ok || len(h.List(nil)) != 0 {
				t.Error("the hub still has the refused job")
			}
			if !req.NotRecorded() || req.TokenCapped() || len(req.JobIDs()) != 0 {
				t.Errorf("the request says not recorded %v, token capped %v, jobs %v; want true, false and none",
					req.NotRecorded(), req.TokenCapped(), req.JobIDs())
			}
			if lines := logs.lines("ERROR"); len(lines) != 1 || !strings.Contains(lines[0], id) {
				t.Errorf("logged %q, want one error line that names job %s", lines, id)
			}

			// The one slot of the owner, and of the token, is free.
			s.startErr = nil
			next, nextReq := asToken(tokenID)
			job, err = h.StartFor(next, twoItems("user:a"), run)
			if err != nil || nextReq.NotRecorded() {
				t.Fatalf("the next start = %v, not recorded %v; want it started", err, nextReq.NotRecorded())
			}
			if _, err := h.Wait(testsupport.Context(t), job.ID); err != nil {
				t.Fatal(err)
			}
			h.Close()
			if n := len(ran); n != 1 {
				t.Errorf("%d runs, want only that of the start that was recorded", n)
			}
			if got, want := s.seen(), []string{"started", "started", "ended"}; !slices.Equal(got, want) {
				t.Errorf("calls = %v, want %v: no end is written for a job that was refused", got, want)
			}
		})
	}
}

// The system's own work is not held up by a row that cannot be written: it is logged and it runs (D-08).
func TestStartForNotRecordedWithoutARequestRuns(t *testing.T) {
	t.Parallel()
	for name, start := range map[string]func(*jobs.Hub, func(context.Context, *jobs.Reporter)) (jobs.Job, error){
		"Start": func(h *jobs.Hub, run func(context.Context, *jobs.Reporter)) (jobs.Job, error) {
			return h.Start(twoItems("system:x"), run)
		},
		"StartFor without a Request": func(h *jobs.Hub, run func(context.Context, *jobs.Reporter)) (jobs.Job, error) {
			return h.StartFor(context.Background(), twoItems("system:x"), run)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := &fakeStore{startErr: errors.New("database is locked")}
			h, _ := storedHub(t, s, jobs.Options{})
			logs := logged(h)
			ran := make(chan struct{})
			job, err := start(h, func(context.Context, *jobs.Reporter) { close(ran) })
			if err != nil {
				t.Fatalf("the start = %v, want the job to start", err)
			}
			testsupport.Await(t, "the run", ran)
			if _, err := h.Wait(testsupport.Context(t), job.ID); err != nil {
				t.Fatal(err)
			}
			if lines := logs.lines("ERROR"); len(lines) != 1 || !strings.Contains(lines[0], job.ID) {
				t.Errorf("logged %q, want one error line that names job %s", lines, job.ID)
			}
		})
	}
}

// gatedKind is the kind of job whose start startGate hands to the test.
const gatedKind = "gated"

// startGate is a Persister that hands the test each write of the start of a gated job, to answer when it likes. A write it
// does not answer ends with its context.
type startGate struct {
	writes chan startWrite
	// over is closed when the test is, so that a failed test does not leave the hub waiting to close.
	over chan struct{}

	mu    sync.Mutex
	ended []jobs.Job
}

type startWrite struct {
	ctx    context.Context
	job    jobs.Job
	answer chan<- error
}

func (g *startGate) Started(ctx context.Context, job jobs.Job) error {
	if job.Kind != gatedKind {
		return nil
	}
	answer := make(chan error, 1)
	select {
	case g.writes <- startWrite{ctx: ctx, job: job, answer: answer}:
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

func (g *startGate) Ended(_ context.Context, job jobs.Job) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.ended = append(g.ended, job)
	return nil
}

func (g *startGate) endOf(id string) (jobs.Job, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	i := slices.IndexFunc(g.ended, func(j jobs.Job) bool { return j.ID == id })
	if i < 0 {
		return jobs.Job{}, false
	}
	return g.ended[i], true
}

// gatedHub is a hub with a startGate, whose writes of a start have an hour unless the test says otherwise: what happens
// meanwhile is then up to the test alone, however slow the machine.
func gatedHub(t *testing.T, o jobs.Options) (*jobs.Hub, *startGate) {
	t.Helper()
	g := &startGate{writes: make(chan startWrite), over: make(chan struct{})}
	o.Store = g
	h := jobs.New(o)
	h.SetStartTimeout(time.Hour)
	h.SetLogger(slog.New(slog.DiscardHandler))
	t.Cleanup(h.Close)
	t.Cleanup(func() { close(g.over) })
	return h, g
}

type started struct {
	job jobs.Job
	err error
}

// finishesUnlessCancelled is a run that finishes its items as done at once, unless it was told to stop before it began.
func finishesUnlessCancelled(ctx context.Context, r *jobs.Reporter) {
	if ctx.Err() == nil {
		r.Finish("n1", jobs.ItemDone, "", "", nil)
		r.Finish("n2", jobs.ItemDone, "", "", nil)
	}
}

// startGated starts a gated job on a goroutine of its own and returns once the write of its start is waiting to be answered.
// The last channel receives the context the run was given, if it runs, before then is called with it.
func startGated(ctx context.Context, t *testing.T, h *jobs.Hub, g *startGate, then func(context.Context, *jobs.Reporter)) (startWrite, <-chan started, <-chan context.Context) {
	t.Helper()
	result := make(chan started, 1)
	ran := make(chan context.Context, 1)
	spec := twoItems("user:a")
	spec.Kind = gatedKind
	go func() {
		job, err := h.StartFor(ctx, spec, func(ctx context.Context, r *jobs.Reporter) {
			ran <- ctx
			then(ctx, r)
		})
		result <- started{job, err}
	}()
	return testsupport.Await(t, "the write of the start", g.writes), result, ran
}

// While its row is being written a job is in the hub and holds its slots, and the hub's other jobs go on. When the write then
// fails, all of it is undone: whoever watched or waited for the job finds it gone, and the slots are free.
func TestStartForNotRecordedUndoesTheWholeStart(t *testing.T) {
	t.Parallel()
	h, g := gatedHub(t, jobs.Options{MaxRunningPerToken: 1})
	ctx, req := asToken("tok-1")
	write, result, ran := startGated(ctx, t, h, g, finishesUnlessCancelled)
	id := write.job.ID

	if job, ok := h.Get(id); !ok || job.State != jobs.JobRunning {
		t.Errorf("Get while the row is written = %q, %v; want the running job", job.State, ok)
	}
	_, events, unsubscribe, err := h.Subscribe(context.Background(), id, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()
	waited := make(chan error, 1)
	go func() {
		_, err := h.Wait(testsupport.Context(t), id)
		waited <- err
	}()
	second, secondReq := asToken("tok-1")
	if _, err := h.StartFor(second, twoItems("user:a"), endAtOnce); !errors.Is(err, jobs.ErrTooManyForToken) || secondReq.NotRecorded() {
		t.Errorf("a second start of the token meanwhile = %v, want the token's cap", err)
	}
	other, err := h.Start(twoItems("user:a"), endAtOnce)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Wait(testsupport.Context(t), other.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.Cancel(id); err != nil {
		t.Errorf("Cancel while the row is written = %v", err)
	}

	write.answer <- errors.New("database is locked")
	got := testsupport.Await(t, "the start", result)
	if !errors.Is(got.err, jobs.ErrNotRecorded) || !req.NotRecorded() {
		t.Fatalf("the start = %v, not recorded %v; want ErrNotRecorded", got.err, req.NotRecorded())
	}
	if evs := drain(t, events); len(evs) != 0 {
		t.Errorf("a subscriber was sent %+v, want its channel closed with nothing", evs)
	}
	if err := testsupport.Await(t, "the waiter", waited); !errors.Is(err, jobs.ErrNotFound) {
		t.Errorf("Wait = %v, want ErrNotFound", err)
	}
	if _, ok := h.Get(id); ok {
		t.Error("Get still finds the refused job")
	}
	if err := h.Cancel(id); !errors.Is(err, jobs.ErrNotFound) {
		t.Errorf("Cancel of the refused job = %v, want ErrNotFound", err)
	}

	next, nextReq := asToken("tok-1")
	nextWrite, nextResult, nextRan := startGated(next, t, h, g, finishesUnlessCancelled)
	nextWrite.answer <- nil
	if got := testsupport.Await(t, "the next start", nextResult); got.err != nil || len(nextReq.JobIDs()) != 1 {
		t.Fatalf("the next start of the token = %v, want its slot free", got.err)
	}
	testsupport.Await(t, "the next run", nextRan)
	h.Close()
	if _, ok := g.endOf(id); ok {
		t.Error("the end of a refused job was written")
	}
	if len(ran) != 0 {
		t.Error("the refused job ran")
	}
}

// A client that leaves while the row is being written does not turn its start into an unrecorded one: the write is not
// cancelled with it, and the job runs.
func TestStartForNotRecordedIsNotCausedByACallerThatLeaves(t *testing.T) {
	t.Parallel()
	g := &startGate{writes: make(chan startWrite), over: make(chan struct{})}
	// The bound is the hub's own here, to see what it is.
	h := jobs.New(jobs.Options{Store: g})
	t.Cleanup(h.Close)
	t.Cleanup(func() { close(g.over) })

	req := &jobs.Request{TokenID: "tok-1"}
	ctx, leave := context.WithCancel(jobs.WithRequest(context.Background(), req))
	defer leave()
	write, result, ran := startGated(ctx, t, h, g, finishesUnlessCancelled)
	leave()
	if err := write.ctx.Err(); err != nil {
		t.Errorf("the write was cancelled with the caller: %v", err)
	}
	// The write is bounded all the same, and knows who asked.
	if end, ok := write.ctx.Deadline(); !ok || time.Until(end) > 5*time.Second {
		t.Errorf("the write's deadline is %v, %v; want one within 5 seconds", end, ok)
	}
	if jobs.RequestFrom(write.ctx) != req {
		t.Error("the write's context does not carry the request")
	}
	write.answer <- nil
	got := testsupport.Await(t, "the start", result)
	if got.err != nil || req.NotRecorded() {
		t.Fatalf("the start = %v, want the job started", got.err)
	}
	runCtx := testsupport.Await(t, "the run", ran)
	if jobs.RequestFrom(runCtx) != nil {
		t.Error("the run's context carries the request")
	}
	ended, err := h.Wait(testsupport.Context(t), got.job.ID)
	if err != nil || ended.State != jobs.JobDone {
		t.Errorf("the job ended %q (%v), want done", ended.State, err)
	}
}

// A Cancel made while the row is being written is kept: the job starts, is told at once, and ends cancelled.
func TestStartForNotRecordedKeepsACancelMadeMeanwhile(t *testing.T) {
	t.Parallel()
	h, g := gatedHub(t, jobs.Options{})
	ctx, _ := asToken("tok-1")
	write, result, ran := startGated(ctx, t, h, g, finishesUnlessCancelled)
	if err := h.Cancel(write.job.ID); err != nil {
		t.Fatal(err)
	}
	write.answer <- nil
	if got := testsupport.Await(t, "the start", result); got.err != nil {
		t.Fatal(got.err)
	}
	if runCtx := testsupport.Await(t, "the run", ran); !errors.Is(runCtx.Err(), context.Canceled) {
		t.Errorf("the run's context: %v, want cancelled", runCtx.Err())
	}
	ended, err := h.Wait(testsupport.Context(t), write.job.ID)
	if err != nil || ended.State != jobs.JobCancelled {
		t.Errorf("the job ended %q (%v), want cancelled", ended.State, err)
	}
}

// Close waits for a start whose row is being written, whichever way the write ends: a refused start leaves it nothing to
// wait for, and one that is recorded runs, ends interrupted and has its end written.
func TestStartForNotRecordedWhileTheHubCloses(t *testing.T) {
	t.Parallel()
	for name, answer := range map[string]error{"the write fails": errors.New("database is locked"), "the write succeeds": nil} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, g := gatedHub(t, jobs.Options{})
			// A job that sees the hub's context end says that Close has begun and is waiting for the runs.
			closing := make(chan struct{})
			if _, err := h.Start(twoItems("user:b"), func(ctx context.Context, _ *jobs.Reporter) {
				<-ctx.Done()
				close(closing)
			}); err != nil {
				t.Fatal(err)
			}
			ctx, req := asToken("tok-1")
			// The run waits for its own context: the hub's cancellation reaches the jobs one after the other.
			write, result, ran := startGated(ctx, t, h, g, func(ctx context.Context, _ *jobs.Reporter) { <-ctx.Done() })
			closed := make(chan struct{})
			go func() {
				defer close(closed)
				h.Close()
			}()
			testsupport.Await(t, "Close to cancel the runs", closing)
			select {
			case <-closed:
				t.Fatal("Close returned while a start was being recorded")
			default:
			}

			write.answer <- answer
			got := testsupport.Await(t, "the start", result)
			testsupport.Await(t, "Close", closed)
			end, written := g.endOf(write.job.ID)
			if answer != nil {
				if !errors.Is(got.err, jobs.ErrNotRecorded) || !req.NotRecorded() || written || len(ran) != 0 {
					t.Errorf("the start = %v, end written %v, runs %d; want refused and nothing else", got.err, written, len(ran))
				}
				return
			}
			if got.err != nil || len(ran) != 1 {
				t.Fatalf("the start = %v, runs %d; want the job started", got.err, len(ran))
			}
			if !written || end.State != jobs.JobInterrupted {
				t.Errorf("the end written %v as %q, want interrupted", written, end.State)
			}
		})
	}
}

// A Persister that does not answer holds a start only so long: then it is refused.
func TestStartForNotRecordedWhenThePersisterDoesNotAnswer(t *testing.T) {
	t.Parallel()
	h, g := gatedHub(t, jobs.Options{})
	h.SetStartTimeout(10 * time.Millisecond)
	ctx, req := asToken("tok-1")
	// The write is taken and never answered, so it ends with its context.
	write, result, ran := startGated(ctx, t, h, g, finishesUnlessCancelled)
	got := testsupport.Await(t, "the start", result)
	if !errors.Is(got.err, jobs.ErrNotRecorded) || !errors.Is(got.err, context.DeadlineExceeded) || !req.NotRecorded() {
		t.Fatalf("the start = %v, want ErrNotRecorded after the bound", got.err)
	}
	if _, ok := h.Get(write.job.ID); ok {
		t.Error("the hub still has the refused job")
	}
	h.Close()
	if len(ran) != 0 {
		t.Error("the refused job ran")
	}
}

// keyRecorder is a Persister that notes the key of the request each start was made with.
type keyRecorder struct {
	mu   sync.Mutex
	keys []*jobs.Key
}

func (k *keyRecorder) Started(ctx context.Context, _ jobs.Job) error {
	var key *jobs.Key
	if q := jobs.RequestFrom(ctx); q != nil {
		key = q.Key
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.keys = append(k.keys, key)
	return nil
}

func (k *keyRecorder) Ended(context.Context, jobs.Job) error { return nil }

// The key of a request reaches the Persister with every job started for it, and a start without one carries none (D-19).
func TestStartForHandsTheKeyOn(t *testing.T) {
	t.Parallel()
	record := &keyRecorder{}
	h := jobs.New(jobs.Options{Store: record})
	t.Cleanup(h.Close)
	key := jobs.Key{Scope: "user:a", Hash: "h", Fingerprint: "f"}
	with := jobs.WithRequest(context.Background(), &jobs.Request{Key: &key})
	for _, ctx := range []context.Context{
		with, with, jobs.WithRequest(context.Background(), &jobs.Request{}), context.Background(),
	} {
		if _, err := h.StartFor(ctx, jobs.Spec{Kind: "pull", Owner: "user:a"}, func(context.Context, *jobs.Reporter) {}); err != nil {
			t.Fatal(err)
		}
	}
	record.mu.Lock()
	defer record.mu.Unlock()
	want := []*jobs.Key{&key, &key, nil, nil}
	if !slices.Equal(record.keys, want) {
		t.Errorf("keys = %v, want %v", record.keys, want)
	}
}
