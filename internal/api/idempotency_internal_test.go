// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"

	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The Idempotency-Key of a start (plan 49-12, JOB-03: D-16, D-17, D-19 to D-21, D-36, D-38, D-42), on start routes that
// belong to these tests, before any real route uses the helper. The hub is a real one with its record in a database in a
// temporary directory.

const (
	keyProbePath    = "/api/probe/{thing}/start"
	largeProbePath  = "/api/probe/{thing}/large"
	largeProbeLimit = 2 << 20
)

type keyProbeRequest struct {
	Name string `json:"name" minLength:"1"`
}

type keyProbeInput struct {
	Thing string `path:"thing"`
	Mode  string `query:"mode"`
	JobStartParams
	IdempotencyParams
	Body keyProbeRequest
}

type keyProbeBody struct {
	httpx.JobLink
	JobOutcome
	JobID string `json:"jobId,omitempty"`
	Note  string `json:"note"`
}

type keyProbeOutput struct {
	httpx.JobLocation
	JobReplay
	Status       int
	CacheControl string `header:"Cache-Control"`
	Body         keyProbeBody
}

// headerAuth is the principal the request's test headers name.
type headerAuth struct{}

func (headerAuth) Authenticate(r *http.Request) (*rbac.Principal, error) {
	name := r.Header.Get("X-Probe-User")
	if name == "" {
		name = "owner"
	}
	p := &rbac.Principal{Type: rbac.PrincipalUser, ID: name, Name: name}
	if id := r.Header.Get("X-Probe-Token"); id != "" {
		p.Token = &rbac.TokenScope{ID: id, Mode: rbac.TokenModeWrite, EnvScope: rbac.TokenEnvsAll}
	}
	return p, nil
}

// keyRig is one process: a hub, its record and the probe routes on them.
type keyRig struct {
	t       *testing.T
	st      *store.Store
	record  *jobstore.Store
	hub     *jobs.Hub
	waits   *JobWaits
	handler http.Handler
	// runs counts the calls of the probe's handler.
	runs atomic.Int32

	mu   sync.Mutex
	ends map[string]chan string
	// act is what the probe's handler does; start a job when nil.
	act func(context.Context) (*keyProbeOutput, error)
}

// keyRigStore is a database with the environment the probe's jobs are of.
func keyRigStore(t *testing.T) *store.Store {
	t.Helper()
	st := storetest.New(t)
	if _, err := st.Write.Exec(`INSERT INTO environments (id, kind, name, socket_path, enabled, created_at, updated_at) VALUES ('env-a', 'agent', 'a', '', 1, 1, 1)`); err != nil {
		t.Fatal(err)
	}
	return st
}

func newKeyRig(t *testing.T, st *store.Store, tune ...func(*JobsDeps)) *keyRig {
	t.Helper()
	k := &keyRig{t: t, st: st, ends: map[string]chan string{}, waits: NewJobWaits(0)}
	k.record = jobstore.New(st, nil, slog.New(slog.DiscardHandler))
	k.hub = jobs.New(jobs.Options{Store: k.record})
	t.Cleanup(k.hub.Close)
	d := JobsDeps{
		Hub: k.hub, Store: k.record, Waits: k.waits, RecheckEvery: time.Millisecond, recheck: quietRecheck,
		IdempotencySecret: []byte("probe-secret-of-32-bytes........"), Log: slog.New(slog.DiscardHandler),
	}
	for _, f := range tune {
		f(&d)
	}
	k.waits = d.Waits
	r := httpx.New(httpx.Options{Authenticator: headerAuth{}, Logger: slog.New(slog.DiscardHandler)})
	starts := NewJobStarts(d)
	handle := func(ctx context.Context, _ *keyProbeInput) (*keyProbeOutput, error) {
		k.runs.Add(1)
		k.mu.Lock()
		act := k.act
		k.mu.Unlock()
		if act == nil {
			act = k.start
		}
		return act(ctx)
	}
	registerStart(r, starts, huma.Operation{OperationID: "keyProbe", Method: http.MethodPost, Path: keyProbePath, DefaultStatus: http.StatusAccepted},
		rbac.Public, handle)
	registerStart(r, starts, huma.Operation{OperationID: "largeProbe", Method: http.MethodPost, Path: largeProbePath, DefaultStatus: http.StatusAccepted,
		MaxBodyBytes: largeProbeLimit}, rbac.Public, handle)
	k.handler = r.Handler()
	return k
}

// startJob starts a job for the request of ctx that runs until finish says how it ends.
func (k *keyRig) startJob(ctx context.Context) (jobs.Job, error) {
	end := make(chan string, 1)
	job, err := k.hub.StartFor(ctx, jobs.Spec{
		Kind: pullJobKind, EnvID: "env-a", Owner: stackJobOwner(httpx.PrincipalFrom(ctx)), Items: []jobs.ItemSpec{{ID: "i1", Label: "one"}},
	}, func(ctx context.Context, rep *jobs.Reporter) {
		select {
		case state := <-end:
			rep.Finish("i1", state, "", "", nil)
		case <-ctx.Done():
		}
	})
	if err != nil {
		return jobs.Job{}, err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.ends[job.ID] = end
	return job, nil
}

func (k *keyRig) start(ctx context.Context) (*keyProbeOutput, error) {
	job, err := k.startJob(ctx)
	if err != nil {
		return nil, huma.Error500InternalServerError("no job")
	}
	return &keyProbeOutput{CacheControl: "no-store", Body: keyProbeBody{JobID: job.ID, Note: "first answer"}}, nil
}

func (k *keyRig) setAct(act func(context.Context) (*keyProbeOutput, error)) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.act = act
}

// finish ends the job in the given item state and waits until the hub has it ended.
func (k *keyRig) finish(id, state string) {
	k.t.Helper()
	k.mu.Lock()
	end := k.ends[id]
	k.mu.Unlock()
	end <- state
	if _, err := k.hub.Wait(testsupport.Context(k.t), id); err != nil {
		k.t.Fatalf("job %s: %v", id, err)
	}
}

// probeRequest is one request to a probe route. The zero value is owner's start of thing "a" with the body name "x" and no key.
type probeRequest struct {
	ctx                 context.Context
	route, thing, query string
	body                string
	reader              io.Reader
	keys                []string
	user, token         string
}

func (k *keyRig) send(r probeRequest) *httptest.ResponseRecorder {
	if r.ctx == nil {
		r.ctx = context.Background()
	}
	if r.route == "" {
		r.route = keyProbePath
	}
	if r.thing == "" {
		r.thing = "a"
	}
	if r.body == "" {
		r.body = `{"name":"x"}`
	}
	if r.reader == nil {
		r.reader = strings.NewReader(r.body)
	}
	req := httptest.NewRequestWithContext(r.ctx, http.MethodPost, strings.Replace(r.route, "{thing}", r.thing, 1)+r.query, r.reader)
	req.Header.Set("Content-Type", "application/json")
	for _, v := range r.keys {
		req.Header.Add("Idempotency-Key", v)
	}
	if r.user != "" {
		req.Header.Set("X-Probe-User", r.user)
	}
	if r.token != "" {
		req.Header.Set("X-Probe-Token", r.token)
	}
	rec := httptest.NewRecorder()
	k.handler.ServeHTTP(rec, req)
	return rec
}

func (k *keyRig) goSend(r probeRequest) <-chan *httptest.ResponseRecorder {
	ch := make(chan *httptest.ResponseRecorder, 1)
	go func() { ch <- k.send(r) }()
	return ch
}

// held blocks until n wait slots are taken.
func (k *keyRig) held(n int) {
	k.t.Helper()
	// testsupport: external, the handler takes its slot on the server's own goroutine and signals nothing
	testsupport.WaitFor(k.t, "the wait slots to be taken", func() bool { return k.waits.Held() == n })
}

func (k *keyRig) rows(table string) int {
	k.t.Helper()
	var n int
	if err := k.st.Read.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
		k.t.Fatal(err)
	}
	return n
}

type probeAnswer struct {
	Type      string `json:"type"`
	JobID     string `json:"jobId"`
	StatusURL string `json:"statusUrl"`
	Note      string `json:"note"`
	Job       *struct {
		ID    string `json:"id"`
		State string `json:"state"`
	} `json:"job"`
}

func probeBody(t *testing.T, rec *httptest.ResponseRecorder) probeAnswer {
	t.Helper()
	var a probeAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &a); err != nil {
		t.Fatalf("decode %s: %v", rec.Body, err)
	}
	return a
}

// assertStarted requires the 202 of a request that started its job, and returns the job's ID.
func assertStarted(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	a := probeBody(t, rec)
	if rec.Code != http.StatusAccepted || a.JobID == "" || a.Job != nil {
		t.Fatalf("answer: %d %s, want a 202 with a jobId", rec.Code, rec.Body)
	}
	if v := rec.Header().Get("Idempotency-Replayed"); v != "" {
		t.Errorf("Idempotency-Replayed = %q on the request that started the job", v)
	}
	return a.JobID
}

// assertRunning requires the 409 of a repeat whose job still runs.
func assertRunning(t *testing.T, rec *httptest.ResponseRecorder, id string) {
	t.Helper()
	a := probeBody(t, rec)
	if rec.Code != http.StatusConflict || a.Type != "job_running" || a.JobID != id || a.StatusURL != "/api/jobs/"+id {
		t.Fatalf("repeat: %d %s, want 409 job_running with jobId %s and its statusUrl", rec.Code, rec.Body, id)
	}
	h := rec.Header()
	if h.Get("Location") != "/api/jobs/"+id || h.Get("Retry-After") != httpx.JobRetryAfter || h.Get("Idempotency-Replayed") != "true" {
		t.Errorf("headers of the 409 = %v, want Location, Retry-After and Idempotency-Replayed", h)
	}
	if ct := h.Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("Content-Type = %q, want a problem", ct)
	}
	assertRepeatHeaders(t, rec)
}

// assertReplayed requires the 200 of a repeat whose job has ended in the given state.
func assertReplayed(t *testing.T, rec *httptest.ResponseRecorder, id, state, note string) {
	t.Helper()
	a := probeBody(t, rec)
	if rec.Code != http.StatusOK || a.JobID != id || a.StatusURL != "/api/jobs/"+id || a.Note != note {
		t.Fatalf("repeat: %d %s, want 200 with jobId %s, its statusUrl and note %q", rec.Code, rec.Body, id, note)
	}
	if a.Job == nil || a.Job.ID != id || a.Job.State != state {
		t.Errorf("job = %s, want %s %s", rec.Body, id, state)
	}
	h := rec.Header()
	if h.Get("Idempotency-Replayed") != "true" || h.Get("Location") != "" || h.Get("Retry-After") != "" || h.Get("Cache-Control") != "no-store" {
		t.Errorf("headers of the 200 = %v, want Idempotency-Replayed, no-store, no Location and no Retry-After", h)
	}
}

func assertRefused(t *testing.T, rec *httptest.ResponseRecorder, status int, problem string) {
	t.Helper()
	if rec.Code != status || probeBody(t, rec).Type != problem {
		t.Fatalf("answer: %d %s, want %d %s", rec.Code, rec.Body, status, problem)
	}
}

func key(k string) []string { return []string{k} }

// assertRepeatHeaders requires what every answer to a repeat carries, once each (D-17).
func assertRepeatHeaders(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	h := rec.Header()
	if v := h.Values("Idempotency-Replayed"); !slices.Equal(v, []string{"true"}) {
		t.Errorf("%d: Idempotency-Replayed = %q, want one true", rec.Code, v)
	}
	if v := h.Values("Cache-Control"); !slices.Equal(v, []string{"no-store"}) {
		t.Errorf("%d: Cache-Control = %q, want one no-store", rec.Code, v)
	}
}

// assertNotARepeat requires an answer that does not say it is one to a repeat.
func assertNotARepeat(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if v := rec.Header().Values("Idempotency-Replayed"); len(v) != 0 {
		t.Errorf("%d %s: Idempotency-Replayed = %q, want none", rec.Code, rec.Body, v)
	}
}

// The first request starts; a repeat tells how its job is doing and starts nothing (D-17, D-42).
func TestIdempotencyHelperRepeatsTheFirstAnswer(t *testing.T) {
	t.Parallel()
	k := newKeyRig(t, keyRigStore(t))
	for _, state := range []string{jobs.ItemDone, jobs.ItemFailed} {
		r := probeRequest{keys: key("key-" + state)}
		before := k.runs.Load()
		id := assertStarted(t, k.send(r))
		assertRunning(t, k.send(r), id)
		k.finish(id, state)
		assertReplayed(t, k.send(r), id, state, "first answer")
		assertReplayed(t, k.send(r), id, state, "first answer")
		if n := k.runs.Load() - before; n != 1 {
			t.Errorf("the handler ran %d times, want once", n)
		}
	}
}

// After a restart, clean or not, a repeat answers from the record, interrupted included (D-17).
func TestIdempotencyHelperAnswersFromTheRecord(t *testing.T) {
	t.Parallel()
	st := keyRigStore(t)
	first := newKeyRig(t, st)
	ended, cut := probeRequest{keys: key("ended")}, probeRequest{keys: key("cut")}
	endedID := assertStarted(t, first.send(ended))
	first.finish(endedID, jobs.ItemDone)
	cutID := assertStarted(t, first.send(cut))
	first.hub.Close()

	next := newKeyRig(t, st)
	assertReplayed(t, next.send(ended), endedID, jobs.JobDone, "first answer")
	assertReplayed(t, next.send(cut), cutID, jobs.JobInterrupted, "first answer")
	if n := next.runs.Load(); n != 0 {
		t.Errorf("the handler ran %d times after the restart, want never", n)
	}
}

// A key that started several jobs names them all, and is answered 200 only when every one has ended.
func TestIdempotencyHelperNamesEveryJobOfAKey(t *testing.T) {
	t.Parallel()
	k := newKeyRig(t, keyRigStore(t))
	var ids []string
	k.setAct(func(ctx context.Context) (*keyProbeOutput, error) {
		for range 2 {
			job, err := k.startJob(ctx)
			if err != nil {
				return nil, err
			}
			ids = append(ids, job.ID)
		}
		return &keyProbeOutput{Body: keyProbeBody{JobID: ids[1], Note: "two"}}, nil
	})
	r := probeRequest{keys: key("k")}
	assertStarted(t, k.send(r))
	conflict := func(rec *httptest.ResponseRecorder) {
		t.Helper()
		var got struct {
			JobID string        `json:"jobId"`
			Jobs  []JobStartRef `json:"jobs"`
		}
		assertRefused(t, rec, http.StatusConflict, "job_running")
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		want := []JobStartRef{{JobID: ids[0], StatusURL: "/api/jobs/" + ids[0]}, {JobID: ids[1], StatusURL: "/api/jobs/" + ids[1]}}
		if got.JobID != "" || !slices.Equal(got.Jobs, want) || rec.Header().Get("Location") != "" || rec.Header().Get("Retry-After") == "" {
			t.Errorf("409: %s %v, want both jobs, no jobId and no Location", rec.Body, rec.Header())
		}
	}
	conflict(k.send(r))
	waiting := k.goSend(probeRequest{keys: key("k"), query: "?wait=true&timeout=50"})
	k.held(1)
	k.finish(ids[0], jobs.ItemDone)
	conflict(k.send(r))
	k.finish(ids[1], jobs.ItemDone)
	assertReplayed(t, testsupport.Await(t, "the waiting repeat", waiting), ids[1], jobs.JobDone, "two")
}

// With wait=true a repeat waits for the first job: 200 when it ends, 409 when the time is up, and never 202 (D-17).
func TestIdempotencyHelperRepeatWaits(t *testing.T) {
	t.Parallel()
	k := newKeyRig(t, keyRigStore(t), func(d *JobsDeps) { d.Waits = NewJobWaits(1) })
	r := probeRequest{keys: key("k")}
	waiting := probeRequest{keys: key("k"), query: "?wait=true&timeout=50"}
	id := assertStarted(t, k.send(r))

	assertRunning(t, k.send(probeRequest{keys: key("k"), query: "?wait=true&timeout=1"}), id)
	if n := k.waits.Held(); n != 0 {
		t.Fatalf("Held() = %d after a timeout, want 0", n)
	}

	ch := k.goSend(waiting)
	k.held(1)
	// The only slot is taken: another waiting repeat is told so, and one that does not wait is answered as ever.
	full := k.send(waiting)
	assertRefused(t, full, http.StatusTooManyRequests, problemTooManyStreams)
	assertRepeatHeaders(t, full)
	if full.Header().Get("Retry-After") == "" {
		t.Error("no Retry-After on the 429 of a repeat")
	}
	assertRunning(t, k.send(r), id)
	k.finish(id, jobs.ItemDone)
	assertReplayed(t, testsupport.Await(t, "the waiting repeat", ch), id, jobs.JobDone, "first answer")

	// A job that has ended needs no slot.
	release, err := acquireSlot(k.waits, &rbac.Principal{Type: rbac.PrincipalUser, ID: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	assertReplayed(t, k.send(waiting), id, jobs.JobDone, "first answer")
	release()
	if n := k.waits.Held(); n != 0 {
		t.Errorf("Held() = %d, want 0", n)
	}
	if n := k.runs.Load(); n != 1 {
		t.Errorf("the handler ran %d times, want once", n)
	}
}

// A repeat's wait ends with the credential as any wait does, and keeps the jobId when the job cannot be followed (D-41).
func TestIdempotencyHelperRepeatWaitEndedByItsRecheck(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		cause error
		want  int
	}{"credential": {errWaitCredential, http.StatusUnauthorized}, "hidden": {errWaitHidden, http.StatusConflict}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			k := newKeyRig(t, keyRigStore(t), func(d *JobsDeps) {
				d.recheck = func(context.Context, JobsDeps, *rbac.Principal, string) error { return tc.cause }
			})
			id := assertStarted(t, k.send(probeRequest{keys: key("k")}))
			rec := testsupport.Await(t, "the waiting repeat", k.goSend(probeRequest{keys: key("k"), query: "?wait=true&timeout=50"}))
			if rec.Code != tc.want {
				t.Fatalf("repeat: %d %s, want %d", rec.Code, rec.Body, tc.want)
			}
			assertRepeatHeaders(t, rec)
			if tc.want == http.StatusConflict {
				assertRunning(t, rec, id)
			} else if rec.Header().Get("WWW-Authenticate") != "" {
				t.Errorf("a session is challenged: %v", rec.Header())
			}
			if n := k.waits.Held(); n != 0 {
				t.Errorf("Held() = %d, want 0", n)
			}
		})
	}
}

// A key names one request: method, path, query without wait and timeout, and the body as sent. It belongs to whoever sent
// it (D-16, D-17).
func TestIdempotencyHelperNamesOneRequestOfOnePrincipal(t *testing.T) {
	t.Parallel()
	k := newKeyRig(t, keyRigStore(t))
	first := probeRequest{keys: key("k"), query: "?mode=fast"}
	id := assertStarted(t, k.send(first))

	for name, r := range map[string]probeRequest{
		"another body":         {keys: key("k"), query: "?mode=fast", body: `{"name":"y"}`},
		"other white space":    {keys: key("k"), query: "?mode=fast", body: `{"name": "x"}`},
		"another path":         {keys: key("k"), query: "?mode=fast", thing: "b"},
		"another route":        {keys: key("k"), query: "?mode=fast", route: largeProbePath},
		"another query":        {keys: key("k"), query: "?mode=slow"},
		"no query":             {keys: key("k")},
		"a parameter repeated": {keys: key("k"), query: "?mode=fast&mode=fast"},
	} {
		rec := k.send(r)
		assertRefused(t, rec, http.StatusUnprocessableEntity, "idempotency_key_mismatch")
		if rec.Header().Get("Idempotency-Replayed") != "true" {
			t.Errorf("%s: no Idempotency-Replayed on the 422", name)
		}
	}
	for _, query := range []string{"?mode=fast&wait=false", "?timeout=7&mode=fast"} {
		assertRunning(t, k.send(probeRequest{keys: key("k"), query: query}), id)
	}
	if n := k.runs.Load(); n != 1 {
		t.Fatalf("the handler ran %d times, want once", n)
	}

	// The same key from another principal is that principal's own, the owner's token and session included.
	others := []probeRequest{
		{keys: key("k"), query: "?mode=fast", user: "someone"},
		{keys: key("k"), query: "?mode=fast", token: "t1"},
		{keys: key("k"), query: "?mode=fast", token: "t2"},
	}
	seen := []string{id}
	for _, r := range others {
		other := assertStarted(t, k.send(r))
		if slices.Contains(seen, other) {
			t.Errorf("%s %s was answered for another principal's job", r.user, r.token)
		}
		seen = append(seen, other)
		assertRunning(t, k.send(r), other)
	}
}

// A key is kept only when a job started, and then also when the handler answers with an error (D-20, D-36, D-38).
func TestIdempotencyHelperKeepsAKeyOnlyForAStartedJob(t *testing.T) {
	t.Parallel()
	k := newKeyRig(t, keyRigStore(t))
	r := probeRequest{keys: key("k")}
	for name, act := range map[string]func(context.Context) (*keyProbeOutput, error){
		"refused": func(context.Context) (*keyProbeOutput, error) {
			return nil, httpx.Problem(http.StatusConflict, "probe_conflict", "no")
		},
		"limited": func(context.Context) (*keyProbeOutput, error) {
			return nil, httpx.TooManyJobs("too_many_probes", "no")
		},
		"no job needed": func(context.Context) (*keyProbeOutput, error) {
			return &keyProbeOutput{Status: http.StatusOK, Body: keyProbeBody{Note: "nothing to do"}}, nil
		},
		"not recorded": func(ctx context.Context) (*keyProbeOutput, error) {
			_, err := k.hub.StartFor(ctx, jobs.Spec{Kind: pullJobKind, EnvID: "no-such-env", Owner: "user:owner"}, func(context.Context, *jobs.Reporter) {})
			return nil, err
		},
	} {
		k.setAct(act)
		for range 2 {
			before := k.runs.Load()
			rec := k.send(r)
			if k.runs.Load() != before+1 || rec.Header().Get("Idempotency-Replayed") != "" {
				t.Fatalf("%s: %d %s was a repeat, want the handler to run again", name, rec.Code, rec.Body)
			}
		}
		if n := k.rows("idempotency_keys"); n != 0 {
			t.Fatalf("%s: %d key rows, want none", name, n)
		}
	}

	var id string
	k.setAct(func(ctx context.Context) (*keyProbeOutput, error) {
		job, err := k.startJob(ctx)
		if err != nil {
			return nil, err
		}
		id = job.ID
		return nil, huma.Error500InternalServerError("after the job started")
	})
	if rec := k.send(r); rec.Code != http.StatusInternalServerError {
		t.Fatalf("the failing start: %d %s", rec.Code, rec.Body)
	}
	before := k.runs.Load()
	assertRunning(t, k.send(r), id)
	k.finish(id, jobs.ItemDone)
	// No first answer was recorded: the route's own fields are empty.
	assertReplayed(t, k.send(r), id, jobs.JobDone, "")
	if k.runs.Load() != before {
		t.Error("a repeat ran the handler")
	}
}

// A key is 1 to 255 visible ASCII characters, sent once (D-21).
func TestIdempotencyHelperChecksTheKey(t *testing.T) {
	t.Parallel()
	k := newKeyRig(t, keyRigStore(t))
	for name, keys := range map[string][]string{
		"two headers":     {"a", "a"},
		"empty":           {""},
		"256 characters":  {strings.Repeat("a", 256)},
		"a space":         {"a b"},
		"a tab":           {"a\tb"},
		"beyond ASCII":    {"caf\u00e9"},
		"a control":       {"a\x7f"},
		"one of two bad":  {"a", ""},
		"a space in last": {"ab "},
	} {
		rec := k.send(probeRequest{keys: keys})
		assertRefused(t, rec, http.StatusBadRequest, "idempotency_key_invalid")
		if strings.Contains(rec.Body.String(), "caf") {
			t.Errorf("%s: the 400 repeats the key: %s", name, rec.Body)
		}
	}
	if n := k.runs.Load(); n != 0 || k.rows("jobs") != 0 {
		t.Fatalf("the handler ran %d times with %d jobs, want nothing started", n, k.rows("jobs"))
	}

	long := strings.Repeat("a", 255)
	plain, quoted := "quoted", `"quoted"`
	ids := map[string]string{}
	for _, v := range []string{long, plain, quoted, "!~"} {
		ids[v] = assertStarted(t, k.send(probeRequest{keys: key(v)}))
		assertRunning(t, k.send(probeRequest{keys: key(v)}), ids[v])
		k.finish(ids[v], jobs.ItemDone) // one owner has at most five jobs running
	}
	if ids[plain] == ids[quoted] {
		t.Error("the quotes of a quoted key do not count")
	}

	// Without the header a start is as it was: no row of a key, however often it is sent.
	if a, b := assertStarted(t, k.send(probeRequest{})), assertStarted(t, k.send(probeRequest{})); a == b {
		t.Error("two starts without a key gave one job")
	}
	if n := k.rows("idempotency_keys"); n != 4 {
		t.Errorf("%d key rows, want one for each of the four keys", n)
	}
}

// Reading the body for the fingerprint changes no refusal of it, and a refused body leaves the key free.
func TestIdempotencyHelperLeavesBodyRefusalsAsTheyAre(t *testing.T) {
	t.Parallel()
	sized := func(n int) string { return `{"name":"` + strings.Repeat("a", n-len(`{"name":""}`)) + `"}` }
	for route, limit := range map[string]int{keyProbePath: 1 << 20, largeProbePath: largeProbeLimit} {
		k := newKeyRig(t, keyRigStore(t))
		for name, tc := range map[string]struct {
			body string
			fail error
			want int
		}{
			"at the limit":   {body: sized(limit), want: http.StatusRequestEntityTooLarge},
			"over the limit": {body: sized(limit + 100), want: http.StatusRequestEntityTooLarge},
			"broken":         {body: `{"name":`, want: http.StatusBadRequest},
			"invalid":        {body: `{"name":""}`, want: http.StatusUnprocessableEntity},
			"unknown field":  {body: `{"name":"x","more":1}`, want: http.StatusUnprocessableEntity},
			"cannot be read": {body: `{"name":`, fail: errors.New("the connection broke"), want: http.StatusInternalServerError},
		} {
			send := func(keys []string) *httptest.ResponseRecorder {
				r := probeRequest{route: route, body: tc.body, keys: keys}
				if tc.fail != nil {
					r.reader = io.MultiReader(strings.NewReader(tc.body), failedReader{tc.fail})
				}
				return k.send(r)
			}
			without, with := send(nil), send(key("k"))
			if without.Code != tc.want || with.Code != tc.want || with.Body.String() != without.Body.String() {
				t.Errorf("%s %s: %d %.200s with a key and %d %.200s without, want both %d and the same", route, name,
					with.Code, with.Body, without.Code, without.Body, tc.want)
			}
		}
		if n := k.runs.Load(); n != 0 || k.rows("idempotency_keys") != 0 {
			t.Fatalf("%s: the handler ran %d times, want never", route, n)
		}
		// The longest body the route takes is read whole, and the fingerprint covers its last byte.
		body := sized(limit - 1)
		id := assertStarted(t, k.send(probeRequest{route: route, body: body, keys: key("k")}))
		assertRunning(t, k.send(probeRequest{route: route, body: body, keys: key("k")}), id)
		other := body[:len(body)-3] + `b"}`
		assertRefused(t, k.send(probeRequest{route: route, body: other, keys: key("k")}), http.StatusUnprocessableEntity, "idempotency_key_mismatch")
	}
}

// deadlines is a response writer that notes the read deadlines set on its request.
type deadlines struct {
	*httptest.ResponseRecorder
	set []bool
}

// SetReadDeadline notes whether a deadline was set or cleared.
func (d *deadlines) SetReadDeadline(at time.Time) error {
	d.set = append(d.set, !at.IsZero())
	return nil
}

// The body is read under the route's own read deadline, which does not outlast the read: a waiting start holds the request
// open for longer. Without a key the request is not touched.
func TestIdempotencyHelperReadsTheBodyUnderTheReadDeadline(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		key  string
		fail error
		set  []bool
	}{
		"no key":         {},
		"read":           {key: "k", set: []bool{true, false}},
		"the read fails": {key: "k", fail: errors.New("too slow"), set: []bool{true}},
	} {
		var body io.Reader = strings.NewReader("abc")
		if tc.fail != nil {
			body = io.MultiReader(body, failedReader{tc.fail})
		}
		r := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/x", body)
		if tc.key != "" {
			r.Header.Set("Idempotency-Key", tc.key)
		}
		orig := r.Body
		w := &deadlines{ResponseRecorder: httptest.NewRecorder()}
		ran := false
		captureStart(humachi.NewContext(&huma.Operation{}, r, w), func(huma.Context) { ran = true })
		if !ran || !slices.Equal(w.set, tc.set) {
			t.Errorf("%s: ran %v with deadlines %v, want %v", name, ran, w.set, tc.set)
		}
		if tc.key == "" && r.Body != orig {
			t.Errorf("%s: the body was replaced", name)
		}
		read, err := io.ReadAll(r.Body)
		if string(read) != "abc" || !errors.Is(err, tc.fail) {
			t.Errorf("%s: the handler reads %q, %v; want the body and the same error", name, read, err)
		}
	}
}

// countedReader counts the reads of a request's body.
type countedReader struct{ reads atomic.Int32 }

func (c *countedReader) Read([]byte) (int, error) {
	c.reads.Add(1)
	return 0, io.EOF
}

type nobodyAuth struct{}

func (nobodyAuth) Authenticate(*http.Request) (*rbac.Principal, error) { return nil, nil }

// A caller the policy refuses gets the policy's answer, and the body is not read for it.
func TestIdempotencyHelperReadsNoBodyForARefusedCaller(t *testing.T) {
	t.Parallel()
	r := httpx.New(httpx.Options{Authenticator: nobodyAuth{}, Logger: slog.New(slog.DiscardHandler)})
	registerStart(r, NewJobStarts(JobsDeps{}), huma.Operation{OperationID: "keyProbe", Method: http.MethodPost, Path: keyProbePath, DefaultStatus: http.StatusAccepted},
		rbac.SelfServiceWrite, func(context.Context, *keyProbeInput) (*keyProbeOutput, error) {
			t.Error("the handler ran")
			return nil, nil
		})
	body := &countedReader{}
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/probe/a/start", body)
	req.Header.Set("Idempotency-Key", "a b")
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || body.reads.Load() != 0 || rec.Header().Get("Idempotency-Replayed") != "" {
		t.Errorf("answer %d %s after %d reads, want 401 and no read", rec.Code, rec.Body, body.reads.Load())
	}
}

// heldAct is a handler that says it was entered and waits to be told what to do.
func heldAct() (act func(context.Context) (*keyProbeOutput, error), entered <-chan struct{}, then chan<- func(context.Context) (*keyProbeOutput, error)) {
	in, do := make(chan struct{}, 8), make(chan func(context.Context) (*keyProbeOutput, error))
	return func(ctx context.Context) (*keyProbeOutput, error) {
		in <- struct{}{}
		select {
		case f := <-do:
			return f(ctx)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}, in, do
}

// Two equal requests at once start one job: the second waits for the first to settle and never reaches the handler (D-19).
// A first one that is refused, or that panics, leaves the key to the second.
func TestIdempotencyHelperStartsOneJobForTwoAtOnce(t *testing.T) {
	t.Parallel()
	refuse := func(context.Context) (*keyProbeOutput, error) {
		return nil, httpx.Problem(http.StatusConflict, "probe_conflict", "no")
	}
	breaks := func(context.Context) (*keyProbeOutput, error) { panic("the handler broke") }
	for name, first := range map[string]func(context.Context) (*keyProbeOutput, error){"started": nil, "refused": refuse, "panicked": breaks} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			k := newKeyRig(t, keyRigStore(t))
			act, entered, then := heldAct()
			k.setAct(act)
			r := probeRequest{keys: key("k")}
			one := k.goSend(r)
			testsupport.Await(t, "the first request in its handler", entered)
			two := k.goSend(r)
			k.held(1)
			if first == nil {
				then <- k.start
				id := assertStarted(t, testsupport.Await(t, "the first answer", one))
				assertRunning(t, testsupport.Await(t, "the second answer", two), id)
				if n := k.runs.Load(); n != 1 {
					t.Errorf("the handler ran %d times, want once", n)
				}
			} else {
				then <- first
				rec := testsupport.Await(t, "the first answer", one)
				if rec.Code < http.StatusBadRequest {
					t.Fatalf("the first answer: %d %s, want a refusal", rec.Code, rec.Body)
				}
				testsupport.Await(t, "the second request in its handler", entered)
				then <- k.start
				assertStarted(t, testsupport.Await(t, "the second answer", two))
			}
			if n := k.waits.Held(); n != 0 {
				t.Errorf("Held() = %d, want 0", n)
			}
			if n := k.rows("jobs"); n != 1 {
				t.Errorf("%d jobs, want one", n)
			}
		})
	}
}

// A second request that waits for the first takes one of the principal's wait slots, and waits no longer than its client
// and the server.
func TestIdempotencyHelperBoundsTheWaitingRepeats(t *testing.T) {
	t.Parallel()
	k := newKeyRig(t, keyRigStore(t), func(d *JobsDeps) { d.Waits = NewJobWaits(1) })
	act, entered, then := heldAct()
	k.setAct(act)
	r := probeRequest{keys: key("k")}
	one := k.goSend(r)
	testsupport.Await(t, "the first request in its handler", entered)

	ctx, leave := context.WithCancel(context.Background())
	t.Cleanup(leave)
	gone := r
	gone.ctx = ctx
	two := k.goSend(gone)
	k.held(1)
	rec := k.send(r)
	assertRefused(t, rec, http.StatusTooManyRequests, problemTooManyStreams)
	if rec.Header().Get("Retry-After") == "" {
		t.Error("no Retry-After on the 429")
	}
	// Nothing has been looked up yet, so it is not known to be a repeat.
	assertNotARepeat(t, rec)
	leave()
	testsupport.Await(t, "the second request to end", two)
	k.held(0)
	if n := k.rows("jobs"); n != 0 {
		t.Errorf("%d jobs, want none yet", n)
	}

	three := k.goSend(r)
	k.held(1)
	k.waits.Stop()
	rec = testsupport.Await(t, "the answer to a waiting request as the server stops", three)
	assertRefused(t, rec, http.StatusServiceUnavailable, problemJobsUnavail)
	assertNotARepeat(t, rec)
	k.held(0)

	then <- k.start
	assertStarted(t, testsupport.Await(t, "the first answer", one))
	if n := k.runs.Load(); n != 1 {
		t.Errorf("the handler ran %d times, want once", n)
	}
}

// Without a secret, or without a record to look the key up in, a start with a key starts nothing; one without works.
func TestIdempotencyHelperStartsNothingWhenItCannotCheckTheKey(t *testing.T) {
	t.Parallel()
	for name, tune := range map[string]func(*JobsDeps){
		"no secret": func(d *JobsDeps) { d.IdempotencySecret = nil },
		"no record": func(d *JobsDeps) { d.Store = nil },
		"the record cannot be read": func(d *JobsDeps) {
			st := storetest.New(t)
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}
			d.Store = jobstore.New(st, nil, slog.New(slog.DiscardHandler))
		},
	} {
		k := newKeyRig(t, keyRigStore(t), tune)
		rec := k.send(probeRequest{keys: key("k")})
		assertRefused(t, rec, http.StatusServiceUnavailable, problemJobsUnavail)
		assertNotARepeat(t, rec)
		if rec.Header().Get("Retry-After") == "" || k.runs.Load() != 0 || k.rows("jobs") != 0 {
			t.Errorf("%s: Retry-After %q and %d runs, want a Retry-After and nothing started", name, rec.Header().Get("Retry-After"), k.runs.Load())
		}
		assertStarted(t, k.send(probeRequest{}))
	}
}

// A start whose input does not take the key ignores the header, whatever it holds.
func TestIdempotencyHelperIgnoresTheHeaderWithoutTheInput(t *testing.T) {
	t.Parallel()
	d := waitReviewDeps(t)
	r := httpx.New(httpx.Options{Authenticator: probeAuth{}, Logger: slog.New(slog.DiscardHandler)})
	runs := 0
	registerStart(r, NewJobStarts(d), huma.Operation{OperationID: "probeStart", Method: http.MethodGet, Path: probePath, DefaultStatus: http.StatusAccepted},
		rbac.Public, func(context.Context, *probeStartInput) (*probeStartOutput, error) {
			runs++
			return &probeStartOutput{}, nil
		})
	for _, v := range []string{"k", "k", "a b"} {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, probePath, nil)
		req.Header.Set("Idempotency-Key", v)
		rec := httptest.NewRecorder()
		r.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted || rec.Header().Get("Idempotency-Replayed") != "" {
			t.Errorf("%q: %d %s, want the plain 202", v, rec.Code, rec.Body)
		}
	}
	doc, err := json.Marshal(r.API().OpenAPI().Paths[probePath])
	if err != nil {
		t.Fatal(err)
	}
	if runs != 3 || strings.Contains(string(doc), "Idempotency") || strings.Contains(string(doc), `"409"`) {
		t.Errorf("%d runs; a route without the key documents it: %s", runs, doc)
	}
}

// unreadableJobs is a record that finds a key and cannot read its job again.
type unreadableJobs struct{ *jobstore.Store }

func (unreadableJobs) Get(context.Context, string) (jobs.Job, bool, error) {
	return jobs.Job{}, false, errors.New("the record cannot be read")
}

// A repeat whose job cannot be read is still known to be a repeat; so is one refused for another request under the key.
func TestIdempotencyHelperMarksEveryAnswerToARepeat(t *testing.T) {
	t.Parallel()
	st := keyRigStore(t)
	first := newKeyRig(t, st)
	assertStarted(t, first.send(probeRequest{keys: key("k")}))

	other := first.send(probeRequest{keys: key("k"), body: `{"name":"y"}`})
	assertRefused(t, other, http.StatusUnprocessableEntity, problemKeyMismatch)
	assertRepeatHeaders(t, other)

	// A second process on the record: its hub does not hold the job, which still reads running, so it asks the record.
	next := newKeyRig(t, st, func(d *JobsDeps) {
		record, ok := d.Store.(*jobstore.Store)
		if !ok {
			t.Fatalf("the rig's record is a %T", d.Store)
		}
		d.Store = unreadableJobs{record}
	})
	rec := next.send(probeRequest{keys: key("k")})
	assertRefused(t, rec, http.StatusServiceUnavailable, problemJobsUnavail)
	assertRepeatHeaders(t, rec)
	if rec.Header().Get("Retry-After") == "" {
		t.Error("no Retry-After on the 503")
	}
}
