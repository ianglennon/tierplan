// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The Idempotency-Key on every route that starts one job (plan 49-17, JOB-03: D-15, D-17, D-19, D-20), with the record of
// jobs the server has behind the hub. The fleet update run takes a key too and has tests of its own (plan 49-13).

// recordJobs gives the fixture a hub that records its jobs, and their keys, in the fixture's database. Call it before the
// routes are built.
func recordJobs(t *testing.T, f *authFixture) *jobs.Hub {
	t.Helper()
	record := jobstore.New(f.st, time.Now, slog.New(slog.DiscardHandler))
	hub := jobs.New(jobs.Options{Store: record})
	t.Cleanup(hub.Close)
	f.jobHub, f.jobRecord, f.jobNow = hub, record, time.Now
	return hub
}

// heldWrites holds the writes a fake daemon receives while it is shut, so that a job which writes stays running. Its pass
// is the daemon's OnWrite.
type heldWrites struct {
	held atomic.Pointer[chan struct{}]
}

func (g *heldWrites) pass(string) {
	if ch := g.held.Load(); ch != nil {
		<-*ch
	}
}

// shut holds every write from now on until the function it returns is called, which the end of the test does too.
func (g *heldWrites) shut(t *testing.T) (open func()) {
	t.Helper()
	ch := make(chan struct{})
	g.held.Store(&ch)
	open = sync.OnceFunc(func() {
		g.held.Store(nil)
		close(ch)
	})
	t.Cleanup(open)
	return open
}

func (g *heldWrites) engine(c *dockertest.FakeConfig) { c.OnWrite = g.pass }

// keyedStart is one start, set up to the request that starts its job.
type keyedStart struct {
	f    *authFixture
	kind string
	// req starts the job, and changed is another request of the same sender: another body where the route has one, else
	// another query. Neither has a key yet.
	req, changed authReq
	// hold keeps the job of the next start running until the function it returns is called.
	hold func(t *testing.T) (release func())
}

// sessionReq is c's request of an environment's route.
func sessionReq(c *roleCaller, path, body string) authReq {
	return authReq{method: http.MethodPost, path: "/api/env/" + c.e.ID + "/" + path, body: body, cookie: c.cookie, csrf: c.csrf}
}

// keyedStack is a swarm environment with one stack whose writes can be held, its hub recording its jobs.
type keyedStack struct {
	f         *envFix
	e         envBody
	admin, op *roleCaller
	st        stackAnswer
	gate      *heldWrites
}

func newKeyedStack(t *testing.T, tune func(*envFix)) *keyedStack {
	t.Helper()
	gate := &heldWrites{}
	f, e := stackEnvCfg(t, gate.engine, func(f *envFix) {
		recordJobs(t, f.authFixture)
		if tune != nil {
			tune(f)
		}
	})
	admin := f.caller(t, e, "envadmin-1", "admin")
	op := f.caller(t, e, "operator-1", "operator")
	return &keyedStack{f: f, e: e, admin: admin, op: op, st: newStack(t, admin, "keyed"), gate: gate}
}

// deployed deploys compose and waits for the deploy to end.
func (k *keyedStack) deployed(t *testing.T, compose string) {
	t.Helper()
	if rec := deployNow(t, k.op, k.st.ID, compose, waitQuery); rec.Code != http.StatusOK {
		t.Fatalf("deploy: %d %s", rec.Code, rec.Body)
	}
}

func (k *keyedStack) start(kind string, c *roleCaller, path, body, otherPath, otherBody string) keyedStart {
	return keyedStart{f: k.f.authFixture, kind: kind, req: sessionReq(c, path, body), changed: sessionReq(c, otherPath, otherBody), hold: k.gate.shut}
}

// keyedShop is newShop with the writes of the next update held and the jobs recorded.
func keyedShop(t *testing.T, gate *heldWrites) *shopFix {
	t.Helper()
	s := newShopCfg(t, gate.engine, func(f *envFix) { recordJobs(t, f.authFixture) }, "web", "api")
	s.move(t, "web", 'b')
	return s
}

// idempotentStarts has a row for every operation that starts one job and takes a key, on a fixture of its own.
var idempotentStarts = []struct {
	name, op string
	setup    func(t *testing.T) keyedStart
}{
	{"pull", "startPull", func(t *testing.T) keyedStart {
		gate := make(chan struct{})
		release := sync.OnceFunc(func() { close(gate) })
		t.Cleanup(release)
		f, e, _ := keyedPullEnv(t, dockertest.FakeConfig{PullHold: gate})
		req := f.pullReq(e, "")
		changed := req
		changed.body = `{"ref":"alpine:3.20"}`
		return keyedStart{f: f.authFixture, kind: "pull", req: req, changed: changed, hold: func(*testing.T) func() { return release }}
	}},
	{"deploy", "deployStack", func(t *testing.T) keyedStart {
		k := newKeyedStack(t, nil)
		v := saveCompose(t, k.op, k.st.ID, composeWeb127, `[]`)
		path := "stacks/" + k.st.ID + "/deploys"
		return k.start("stack_deploy", k.op, path, `{"draftVersion":`+itoaT(v)+`}`, path, `{"draftVersion":`+itoaT(v+1)+`}`)
	}},
	{"roll back", "rollbackStack", func(t *testing.T) keyedStart {
		k := newKeyedStack(t, nil)
		k.deployed(t, composeWeb127)
		k.deployed(t, composeWeb128)
		path := rollbackPath(k.st.ID)
		return k.start("stack_deploy", k.op, path, `{}`, path, `{"mode":"rollback"}`)
	}},
	{"stop", "stopStack", func(t *testing.T) keyedStart {
		k := newKeyedStack(t, nil)
		k.deployed(t, composeWeb127)
		return k.start("stack_stop", k.op, stopPath(k.st.ID), "", stopPath(k.st.ID)+"?again=1", "")
	}},
	{"start", "startStack", func(t *testing.T) keyedStart {
		k := newKeyedStack(t, nil)
		k.deployed(t, composeWeb127)
		if rec := k.op.do(http.MethodPost, stopPath(k.st.ID)+waitQuery, ""); rec.Code != http.StatusOK {
			t.Fatalf("stop: %d %s", rec.Code, rec.Body)
		}
		return k.start("stack_start", k.op, startPath(k.st.ID), "", startPath(k.st.ID)+"?again=1", "")
	}},
	{"remove", "removeStack", func(t *testing.T) keyedStart {
		k := newKeyedStack(t, nil)
		k.deployed(t, composeWeb127)
		path := removePath(k.st.ID)
		return k.start("stack_remove", k.admin, path, removeBody("keyed", false), path, removeBody("keyed", true))
	}},
	{"image update", "runImageUpdate", func(t *testing.T) keyedStart {
		gate := &heldWrites{}
		f, e := updateEnvTuned(t, newScriptedHeads(map[string]headAnswer{"team/web": {digest: updDigest('b')}}),
			func(f *envFix) { recordJobs(t, f.authFixture) }, gate.engine, plainService("web", 'a'))
		if rec := f.checkNow(t, e); rec.code != http.StatusOK {
			t.Fatalf("check now: %d %s", rec.code, rec.body)
		}
		op := f.caller(t, e, "operator-1", "operator")
		return keyedStart{f: f.authFixture, kind: "image_update", hold: gate.shut,
			req:     sessionReq(op, "updates/run", updateRunBody("web", nil)),
			changed: sessionReq(op, "updates/run", updateRunBody("web", map[string]string{"web": updDigest('b')}))}
	}},
	// An update of a service of a stack is a deploy of the stack, and the key names that deploy.
	{"image update of a stack", "runImageUpdate", func(t *testing.T) keyedStart {
		gate := &heldWrites{}
		s := keyedShop(t, gate)
		return keyedStart{f: s.f.authFixture, kind: "stack_deploy", hold: gate.shut,
			req:     sessionReq(s.operator, "updates/run", stackRunBody("service", "shop_web", nil)),
			changed: sessionReq(s.operator, "updates/run", stackRunBody("stack", "shop", nil))}
	}},
}

// Every start that takes a key starts one job however often it is sent: 409 while the job runs, 422 for another request
// under the key, and once it has ended 200 with the first answer and the job (D-15, D-17).
func TestIdempotencyOnEveryStart(t *testing.T) {
	t.Parallel()
	for _, row := range idempotentStarts {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			assertStartsOnce(t, row.setup(t))
		})
	}

	t.Run("every operation that takes a key has a row", func(t *testing.T) {
		t.Parallel()
		documented := keyedOperations(t)
		// The fleet update run starts a job in every environment and has tests of its own (plan 49-13).
		delete(documented, "runFleetUpdates")
		rows := map[string]bool{}
		for _, row := range idempotentStarts {
			rows[row.op] = true
		}
		got, want := slices.Sorted(maps.Keys(rows)), slices.Sorted(maps.Keys(documented))
		if !slices.Equal(got, want) {
			t.Errorf("rows for %v\nopenapi.json documents Idempotency-Key on %v", got, want)
		}
	})
}

// keyedOperations are the operations of openapi.json that document the Idempotency-Key header.
func keyedOperations(t *testing.T) map[string]bool {
	t.Helper()
	raw, err := os.ReadFile("../../openapi.json")
	if err != nil {
		t.Fatalf("read openapi.json: %v", err)
	}
	var doc struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode openapi.json: %v", err)
	}
	ops := map[string]bool{}
	for _, item := range doc.Paths {
		for _, rawOp := range item {
			var op struct {
				OperationID string `json:"operationId"`
				Parameters  []struct {
					Name string `json:"name"`
				} `json:"parameters"`
			}
			// A path item also holds members that are not operations.
			if json.Unmarshal(rawOp, &op) != nil {
				continue
			}
			for _, p := range op.Parameters {
				if p.Name == "Idempotency-Key" {
					ops[op.OperationID] = true
				}
			}
		}
	}
	return ops
}

// assertStartsOnce sends one start of s with a key as often as a client that lost the answers would.
func assertStartsOnce(t *testing.T, s keyedStart) {
	t.Helper()
	release := s.hold(t)
	jobsBefore := s.f.tableRows(t, "jobs")
	heldBefore := len(s.f.jobHub.List(func(jobs.Job) bool { return true }))
	req := keyed(s.req, "k-1")

	first := s.f.call(t, req)
	id := assertAccepted(t, first)
	if first.Header().Get("Idempotency-Replayed") != "" {
		t.Errorf("Idempotency-Replayed on the first answer")
	}
	assertStoredAnswer(t, s.f, first)
	assertKeyRunning(t, s.f.call(t, req), id)
	if rec := s.f.call(t, keyed(s.changed, "k-1")); rec.Code != http.StatusUnprocessableEntity || problemType(t, rec) != "idempotency_key_mismatch" {
		t.Errorf("another request under the key: %d %s, want 422 idempotency_key_mismatch", rec.Code, rec.Body)
	}

	release()
	ended, err := s.f.jobHub.Wait(testsupport.Context(t), id)
	if err != nil {
		t.Fatalf("job %s: %v", id, err)
	}
	if ended.Kind != s.kind || ended.State != jobs.JobDone {
		t.Errorf("the job = %s %s, want a done %s: %+v", ended.Kind, ended.State, s.kind, ended.Items)
	}
	audits := s.f.auditRows(t)
	assertReplayOfFirst(t, s, first, s.f.call(t, req), id)

	if n := s.f.tableRows(t, "jobs"); n != jobsBefore+1 {
		t.Errorf("%d jobs on record, want %d: the repeats start nothing", n, jobsBefore+1)
	}
	if n := len(s.f.jobHub.List(func(jobs.Job) bool { return true })); n != heldBefore+1 {
		t.Errorf("the hub holds %d jobs, want %d", n, heldBefore+1)
	}
	if n := s.f.auditRows(t); n != audits {
		t.Errorf("%d audit rows after the repeat, want the %d before it", n, audits)
	}
}

// assertReplayOfFirst requires the 200 of a repeat whose job has ended: the first answer, as the route's body type reads it
// back, field for field, and in job what the job route answers the same caller.
func assertReplayOfFirst(t *testing.T, s keyedStart, first, rec *httptest.ResponseRecorder, id string) {
	t.Helper()
	if rec.Code != http.StatusOK || rec.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("repeat after the job ended: %d %v %s, want a replayed 200", rec.Code, rec.Header(), rec.Body)
	}
	if cc := rec.Header().Values("Cache-Control"); len(cc) != 1 || cc[0] != "no-store" {
		t.Errorf("Cache-Control = %v, want one no-store", cc)
	}
	a := answerStart(t, rec)
	if a.JobID != id || a.StatusURL != "/api/jobs/"+id || a.Job == nil {
		t.Fatalf("the repeat = %s, want jobId, statusUrl and job", rec.Body)
	}
	read := s.req
	read.method, read.path, read.body = http.MethodGet, a.StatusURL, ""
	if want := s.f.call(t, read); want.Code != http.StatusOK || string(bytes.TrimSpace(want.Body.Bytes())) != string(a.Job) {
		t.Errorf("job = %s\nwant what the job route answers: %d %s", a.Job, want.Code, want.Body)
	}
	var was, is map[string]any
	if err := json.Unmarshal(first.Body.Bytes(), &was); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &is); err != nil {
		t.Fatal(err)
	}
	delete(is, "job")
	if !reflect.DeepEqual(was, is) {
		t.Errorf("the repeat = %s\nwant the first answer: %s", rec.Body, first.Body)
	}
}

// assertStoredAnswer requires that what is kept of the first answer, in clear for a day, is the body the caller was sent and
// nothing more: every field of it, less statusUrl, which a repeat derives from jobId again.
func assertStoredAnswer(t *testing.T, f *authFixture, first *httptest.ResponseRecorder) {
	t.Helper()
	var stored string
	if err := f.st.Read.QueryRow(`SELECT COALESCE(answer, '') FROM idempotency_keys`).Scan(&stored); err != nil {
		t.Fatalf("read the stored answer: %v", err)
	}
	var was, is map[string]any
	if err := json.Unmarshal(first.Body.Bytes(), &was); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(stored), &is); err != nil {
		t.Fatalf("decode the stored answer %q: %v", stored, err)
	}
	delete(was, "statusUrl")
	if !reflect.DeepEqual(was, is) {
		t.Errorf("stored %s\nwant the body that was sent, less statusUrl: %s", stored, first.Body)
	}
}

func (f *authFixture) tableRows(t *testing.T, table string) int {
	t.Helper()
	var n int
	if err := f.st.Read.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil { //nolint:gosec // G202: the table names are the test's own
		t.Fatal(err)
	}
	return n
}

func (f *authFixture) auditRows(t *testing.T) int {
	t.Helper()
	return f.tableRows(t, "audit_log")
}

// Two deploys sent with one key while the first is still in its handler store one revision, take one lock and start one
// job: the second waits for the first and is told its job (D-19).
func TestIdempotencyDeployTwiceIsOneRevision(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{}, 2)
	through := make(chan struct{})
	letThrough := sync.OnceFunc(func() { close(through) })
	k := newKeyedStack(t, func(f *envFix) {
		f.stackBeforeJob = func(context.Context) {
			entered <- struct{}{}
			<-through
		}
	})
	t.Cleanup(letThrough)
	v := saveCompose(t, k.op, k.st.ID, composeWeb127, `[]`)
	req := keyed(sessionReq(k.op, "stacks/"+k.st.ID+"/deploys", `{"draftVersion":`+itoaT(v)+`}`), "k-1")
	open := k.gate.shut(t)

	firstCh := sendWait(t, k.f, req)
	testsupport.Await(t, "the first deploy to reach its job's start", entered)
	secondCh := sendWait(t, k.f, req)
	waitHeld(t, k.f, 1)
	letThrough()
	first, second := testsupport.Await(t, "the first deploy", firstCh), testsupport.Await(t, "the second deploy", secondCh)

	id := assertAccepted(t, first)
	assertKeyRunning(t, second, id)
	if revs := k.f.revisions(t, k.st.ID); len(revs) != 1 {
		t.Errorf("revisions = %+v, want one", revs)
	}
	if held, ok := k.f.stackLocks.Held(k.e.ID); !ok {
		t.Error("the deploy holds no lock while it runs")
	} else if n := len(k.f.jobHub.List(func(j jobs.Job) bool { return !j.Finished() })); n != 1 {
		t.Errorf("%d jobs run with the lock %+v, want one", n, held)
	}
	if n := len(entered); n != 0 {
		t.Errorf("%d more deploys reached their job's start, want none", n)
	}
	open()
	k.f.awaitDeploy(t, id)
	assertNoLock(t, k.f, k.e.ID)
	if n := k.f.tableRows(t, "jobs"); n != 1 {
		t.Errorf("%d jobs on record, want one", n)
	}
	if n := k.f.jobWaits.Held(); n != 0 {
		t.Errorf("Held() = %d, want 0", n)
	}
}

// A deploy refused because the draft changed or the environment is locked stores no key: the same key starts the deploy
// once the refusal is past (D-20).
func TestIdempotencyDeployTwiceRefusedLeavesTheKeyFree(t *testing.T) {
	t.Parallel()
	k := newKeyedStack(t, nil)
	v := saveCompose(t, k.op, k.st.ID, composeWeb127, `[]`)
	path := "stacks/" + k.st.ID + "/deploys"
	req := keyed(sessionReq(k.op, path, `{"draftVersion":`+itoaT(v)+`}`), "k-1")

	// The draft is saved again, so the version the request names is old.
	saveCompose(t, k.op, k.st.ID, composeWeb128, `[]`)
	if rec := k.f.call(t, req); rec.Code != http.StatusConflict || rec.Header().Get("Idempotency-Replayed") != "" {
		t.Fatalf("a deploy of an old draft: %d %s, want 409", rec.Code, rec.Body)
	}
	if n := k.f.tableRows(t, "idempotency_keys"); n != 0 {
		t.Fatalf("%d key rows after a refusal, want none", n)
	}
	open := k.gate.shut(t)
	// The key is free, so it takes the request for the new draft: no mismatch.
	now := keyed(sessionReq(k.op, path, `{"draftVersion":`+itoaT(v+1)+`}`), "k-1")

	other := newStack(t, k.admin, "locks")
	ov := saveCompose(t, k.op, other.ID, composeWeb127, `[]`)
	running := assertAccepted(t, k.f.call(t, sessionReq(k.op, "stacks/"+other.ID+"/deploys", `{"draftVersion":`+itoaT(ov)+`}`)))
	if rec := k.f.call(t, now); rec.Code != http.StatusConflict || problemType(t, rec) != "operation_locked" {
		t.Fatalf("a deploy while another holds the lock: %d %s, want 409 operation_locked", rec.Code, rec.Body)
	}
	open()
	k.f.awaitDeploy(t, running)
	id := assertAccepted(t, k.f.call(t, now))
	k.f.awaitDeploy(t, id)
}
