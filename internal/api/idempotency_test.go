// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/access"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The Idempotency-Key on the image pull, the first route that takes it (plan 49-12, JOB-03), with the record of jobs the
// server has behind the hub.

// jobClock is the clock of the job hub and of the keys' age, which a test moves while the server runs.
type jobClock struct{ ahead atomic.Int64 }

func (c *jobClock) now() time.Time {
	return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(c.ahead.Load()))
}

// keyedPullEnv is waitingPullEnv with a recorded job hub.
func keyedPullEnv(t *testing.T, cfg dockertest.FakeConfig) (*envFix, envBody, *jobClock) {
	t.Helper()
	clk := &jobClock{}
	f, e := waitingPullEnv(t, cfg, func(f *envFix) {
		record := jobstore.New(f.st, clk.now, slog.New(slog.DiscardHandler))
		f.jobHub = jobs.New(jobs.Options{Now: clk.now, Store: record})
		t.Cleanup(f.jobHub.Close)
		f.jobRecord, f.jobNow = record, clk.now
	})
	return f, e, clk
}

// keyed adds the Idempotency-Key header to a request.
func keyed(r authReq, key string) authReq {
	headers := map[string]string{"Idempotency-Key": key}
	for k, v := range r.headers {
		headers[k] = v
	}
	r.headers = headers
	return r
}

// enginePulls is how many pulls the engine was asked for.
func (f *envFix) enginePulls() int {
	n := 0
	for _, w := range f.fake.Writes() {
		if strings.HasPrefix(w, "POST /images/create") {
			n++
		}
	}
	return n
}

// pullEnded blocks until the job has ended.
func (f *envFix) pullEnded(t *testing.T, id string) {
	t.Helper()
	if _, err := f.jobHub.Wait(testsupport.Context(t), id); err != nil {
		t.Fatalf("job %s: %v", id, err)
	}
}

// assertKeyRunning requires the 409 of a repeated pull whose job runs.
func assertKeyRunning(t *testing.T, rec *httptest.ResponseRecorder, id string) {
	t.Helper()
	a := answerStart(t, rec)
	if rec.Code != http.StatusConflict || problemType(t, rec) != "job_running" || a.JobID != id || a.StatusURL != "/api/jobs/"+id {
		t.Fatalf("repeat: %d %s, want 409 job_running for %s", rec.Code, rec.Body, id)
	}
	if rec.Header().Get("Location") != "/api/jobs/"+id || rec.Header().Get("Retry-After") == "" || rec.Header().Get("Idempotency-Replayed") != "true" {
		t.Errorf("headers = %v, want Location, Retry-After and Idempotency-Replayed", rec.Header())
	}
}

// assertKeyReplayed requires the 200 of a repeated pull whose job has ended, holding the first answer field for field.
func assertKeyReplayed(t *testing.T, f *envFix, first, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("repeat: %d %s, want a replayed answer", rec.Code, rec.Body)
	}
	if state := assertEnded(t, f, rec); state != jobs.JobDone {
		t.Errorf("job.state = %q, want done", state)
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

// A pull sent twice with one key pulls once: 409 while it runs, then the first answer with the ended job, and neither
// repeat is audited (D-17, D-42).
func TestIdempotencyPullRepeated(t *testing.T) {
	t.Parallel()
	gate, release := holdPulls(t)
	f, e, _ := keyedPullEnv(t, dockertest.FakeConfig{PullHold: gate})
	req := keyed(f.pullReq(e, ""), "nightly-1")

	first := f.call(t, req)
	id := assertAccepted(t, first)
	if first.Header().Get("Idempotency-Replayed") != "" {
		t.Errorf("Idempotency-Replayed on the first answer")
	}
	assertKeyRunning(t, f.call(t, req), id)
	release()
	f.pullEnded(t, id)
	audits := f.auditCount(t)
	assertKeyReplayed(t, f, first, f.call(t, req))
	assertKeyReplayed(t, f, first, f.call(t, keyed(f.pullReq(e, "?wait=true&timeout=50"), "nightly-1")))
	if n := f.enginePulls(); n != 1 {
		t.Errorf("the engine was asked %d times, want once", n)
	}
	if n := f.auditCount(t); n != audits {
		t.Errorf("%d audit rows after the repeats, want the %d before them", n, audits)
	}
	if n := f.countRows(t, "jobs"); n != 1 {
		t.Errorf("%d jobs, want one", n)
	}
}

// A key names one request and belongs to who sent it: another image or environment is refused, and another token, the
// session and another person each start a job of their own (D-16, D-17).
func TestIdempotencyPullKeyBelongsToItsSender(t *testing.T) {
	t.Parallel()
	gate, _ := holdPulls(t)
	f, e, _ := keyedPullEnv(t, dockertest.FakeConfig{PullHold: gate})
	f.addEnvUser(t, "operator-1", e.ID, "operator")
	f.addEnvUser(t, "operator-2", e.ID, "operator")
	_, one := mintModeToken(t, f.authFixture, "operator-1", "write")
	_, two, err := f.access.CreateToken(context.Background(), tokenActor("operator-1"), "id-operator-1", access.CreateTokenInput{Name: "second", Mode: "write"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Write.Exec(`INSERT INTO environments (id, kind, name, socket_path, enabled, created_at, updated_at) VALUES ('env-other','agent','other','',1,1,1)`); err != nil {
		t.Fatal(err)
	}

	id := assertAccepted(t, f.call(t, keyed(bearerPull(one, e, ""), "k")))
	other := bearerPull(one, e, "")
	other.body = `{"ref":"alpine:3.20"}`
	elsewhere := bearerPull(one, envBody{ID: "env-other"}, "")
	elsewhere.body = pullBusybox
	f.addEnvRole(t, "operator-1", "env-other", "operator")
	for name, r := range map[string]authReq{"another image": other, "another environment": elsewhere} {
		rec := f.call(t, keyed(r, "k"))
		if rec.Code != http.StatusUnprocessableEntity || problemType(t, rec) != "idempotency_key_mismatch" {
			t.Errorf("%s: %d %s, want 422 idempotency_key_mismatch", name, rec.Code, rec.Body)
		}
	}

	seen := []string{id}
	f.addUser(t, "viewer-turned", false)
	f.addEnvRole(t, "viewer-turned", e.ID, "operator")
	cookie, csrf := f.signIn(t, "operator-1", false)
	session := authReq{method: http.MethodPost, path: "/api/env/" + e.ID + "/images/pull", body: pullBusybox, cookie: cookie, csrf: csrf}
	cookie2, csrf2 := f.signIn(t, "operator-2", false)
	person := authReq{method: http.MethodPost, path: session.path, body: pullBusybox, cookie: cookie2, csrf: csrf2}
	for name, r := range map[string]authReq{"another token": bearerPull(two, e, ""), "the person's session": session, "another person": person} {
		own := assertAccepted(t, f.call(t, keyed(r, "k")))
		if slices.Contains(seen, own) {
			t.Errorf("%s was answered with another sender's job", name)
		}
		seen = append(seen, own)
		assertKeyRunning(t, f.call(t, keyed(r, "k")), own)
	}
}

// A repeat passes today's access checks before it is told anything, and a rotated token keeps its keys (D-16).
func TestIdempotencyPullChecksTheCallerAgain(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(t *testing.T, f *envFix)
		status int
	}{
		"made a viewer": {func(t *testing.T, f *envFix) {
			t.Helper()
			if _, err := f.st.Write.Exec(`UPDATE role_assignments SET role_id = 'viewer' WHERE principal_id = 'id-operator-1'`); err != nil {
				t.Fatal(err)
			}
		}, http.StatusForbidden},
		"the environment is taken away": {func(t *testing.T, f *envFix) {
			t.Helper()
			if _, err := f.st.Write.Exec(`DELETE FROM role_assignments WHERE principal_id = 'id-operator-1'`); err != nil {
				t.Fatal(err)
			}
		}, http.StatusNotFound},
		"token writes switched off": {func(_ *testing.T, f *envFix) { f.inst.ApplyAPITokenWrites(false) }, http.StatusForbidden},
		"tokens switched off":       {func(_ *testing.T, f *envFix) { f.inst.ApplyAPITokens(false) }, http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, e, _ := keyedPullEnv(t, dockertest.FakeConfig{})
			f.addEnvUser(t, "operator-1", e.ID, "operator")
			_, secret := mintModeToken(t, f.authFixture, "operator-1", "write")
			req := keyed(bearerPull(secret, e, ""), "k")
			id := assertAccepted(t, f.call(t, req))
			f.pullEnded(t, id)
			tc.change(t, f)
			rec := f.call(t, req)
			if rec.Code != tc.status || rec.Header().Get("Idempotency-Replayed") != "" || strings.Contains(rec.Body.String(), id) {
				t.Errorf("repeat: %d %v %s, want the usual %d and nothing of the job", rec.Code, rec.Header(), rec.Body, tc.status)
			}
		})
	}

	t.Run("a rotated token", func(t *testing.T) {
		t.Parallel()
		f, e, _ := keyedPullEnv(t, dockertest.FakeConfig{})
		f.addEnvUser(t, "operator-1", e.ID, "operator")
		tokenID, secret := mintModeToken(t, f.authFixture, "operator-1", "write")
		first := f.call(t, keyed(bearerPull(secret, e, ""), "k"))
		f.pullEnded(t, assertAccepted(t, first))
		_, rotated, err := f.access.RotateToken(context.Background(), tokenActor("operator-1"), "id-operator-1", tokenID, access.RotateTokenInput{StopPrevious: true})
		if err != nil {
			t.Fatal(err)
		}
		rec := f.call(t, keyed(bearerPull(rotated, e, ""), "k"))
		if rec.Code != http.StatusOK || rec.Header().Get("Idempotency-Replayed") != "true" || answerStart(t, rec).JobID != answerStart(t, first).JobID {
			t.Errorf("repeat with the rotated secret: %d %s, want the first job", rec.Code, rec.Body)
		}
	})
}

// A refused pull leaves its key free: the same key starts the job once the refusal is past (D-20).
func TestIdempotencyPullRefusalLeavesTheKeyFree(t *testing.T) {
	t.Parallel()
	gate, _ := holdPulls(t)
	f, e, _ := keyedPullEnv(t, dockertest.FakeConfig{PullHold: gate})

	unknown := keyed(f.pullReq(envBody{ID: "no-such-env"}, ""), "k")
	invalid := keyed(f.pullReq(e, ""), "k")
	invalid.body = `{"ref":"NOT A REF"}`
	for name, tc := range map[string]struct {
		req  authReq
		want int
	}{"404": {unknown, http.StatusNotFound}, "422": {invalid, http.StatusUnprocessableEntity}} {
		if rec := f.call(t, tc.req); rec.Code != tc.want {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if n := f.countRows(t, "idempotency_keys"); n != 0 {
		t.Fatalf("%d key rows after refusals, want none", n)
	}

	var running []string
	for range 5 {
		running = append(running, assertAccepted(t, f.call(t, f.pullReq(e, ""))))
	}
	req := keyed(f.pullReq(e, ""), "k")
	for range 2 {
		if rec := f.call(t, req); rec.Code != http.StatusTooManyRequests || rec.Header().Get("Idempotency-Replayed") != "" {
			t.Fatalf("at the limit: %d %s, want 429", rec.Code, rec.Body)
		}
	}
	if err := f.jobHub.Cancel(running[0]); err != nil {
		t.Fatal(err)
	}
	f.pullEnded(t, running[0])
	id := assertAccepted(t, f.call(t, req))
	assertKeyRunning(t, f.call(t, req), id)
}

// A key is remembered for 24 hours from its first use, and then starts again (D-18).
func TestIdempotencyPullForgetsAKeyAfterADay(t *testing.T) {
	t.Parallel()
	f, e, clk := keyedPullEnv(t, dockertest.FakeConfig{})
	req := keyed(f.pullReq(e, ""), "k")
	first := f.call(t, req)
	id := assertAccepted(t, first)
	f.pullEnded(t, id)

	clk.ahead.Store(int64(24*time.Hour - time.Second))
	assertKeyReplayed(t, f, first, f.call(t, req))
	clk.ahead.Store(int64(24 * time.Hour))
	again := assertAccepted(t, f.call(t, req))
	if again == id {
		t.Error("a day later the key still names the old job")
	}
}

// Neither the key nor the body as sent is anywhere in clear: not in the database, the audit log, the server's log or an
// answer (D-21).
func TestIdempotencyKeyIsNowhereInClear(t *testing.T) {
	t.Parallel()
	const sentinel = "sentinel-KEY-7f3a9c1e5b2d48a6"
	const body = `{ "ref" :  "busybox:1.36.1" }`
	gate, release := holdPulls(t)
	f, e, _ := keyedPullEnv(t, dockertest.FakeConfig{PullHold: gate})
	req := keyed(f.pullReq(e, ""), sentinel)
	req.body = body

	answers := []*httptest.ResponseRecorder{f.call(t, req)}
	id := assertAccepted(t, answers[0])
	answers = append(answers, f.call(t, req))
	release()
	f.pullEnded(t, id)
	answers = append(answers, f.call(t, req))
	other := req
	other.body = pullBusybox
	answers = append(answers, f.call(t, other))
	bad := keyed(f.pullReq(e, ""), sentinel+" spaced")
	answers = append(answers, f.call(t, bad))
	for i, want := range []int{http.StatusAccepted, http.StatusConflict, http.StatusOK, http.StatusUnprocessableEntity, http.StatusBadRequest} {
		rec := answers[i]
		if rec.Code != want {
			t.Fatalf("answer %d: %d %s, want %d", i, rec.Code, rec.Body, want)
		}
		head, err := json.Marshal(rec.Header())
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(rec.Body.String()+string(head), sentinel) {
			t.Errorf("answer %d holds the key: %s %s", i, head, rec.Body)
		}
	}

	if strings.Contains(f.logs.String(), sentinel) {
		t.Error("the server's log holds the key")
	}
	var audits string
	if err := f.st.Read.QueryRow(`SELECT COALESCE(group_concat(actor_name || ' ' || action || ' ' || target_id || ' ' || reason || ' ' || user_agent || ' ' || details, ' '), '') FROM audit_log`).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(audits, "busybox") || strings.Contains(audits, sentinel) || strings.Contains(audits, body) {
		t.Errorf("the audit log = %s, want the pull and neither the key nor the body", audits)
	}

	var seq int
	var name, path string
	if err := f.st.Read.QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &path); err != nil {
		t.Fatal(err)
	}
	var file []byte
	for _, p := range []string{path, path + "-wal"} {
		b, err := os.ReadFile(p) //nolint:gosec // G304: the database in the test's own temporary directory
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		file = append(file, b...)
	}
	// The reference as normalised is stored, so the file that was read is the one the job went into.
	if !strings.Contains(string(file), "docker.io/library/busybox:1.36.1") {
		t.Fatal("the database file does not hold the job")
	}
	if strings.Contains(string(file), sentinel) || strings.Contains(string(file), body) {
		t.Error("the database holds the key or the body in clear")
	}
}

// Twenty equal deploys sent at once start one (D-19). The first is held in its handler until every other either waits for
// it, holding one of the sender's eight wait slots, or has been refused for want of a slot and been sent again later.
func TestIdempotencyTwentyAtOnce(t *testing.T) {
	t.Parallel()
	const n, slots = 20, 8
	entered := make(chan struct{}, n)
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
	req := keyed(sessionReq(k.op, "stacks/"+k.st.ID+"/deploys", `{"draftVersion":`+itoaT(v)+`}`), "k-20")
	open := k.gate.shut(t)

	begin := make(chan struct{})
	answers := make(chan *httptest.ResponseRecorder, n)
	for range n {
		go func() {
			<-begin
			answers <- k.f.do(t, k.f.h, req)
		}()
	}
	close(begin)
	testsupport.Await(t, "the first deploy to reach its job's start", entered)
	// One is in the handler and eight wait for it, so the eleven others have no slot to wait with.
	for range n - 1 - slots {
		if rec := testsupport.Await(t, "a deploy refused a slot", answers); rec.Code != http.StatusTooManyRequests || problemType(t, rec) != "too_many_streams" {
			t.Fatalf("a deploy beyond the slots: %d %s, want 429 too_many_streams", rec.Code, rec.Body)
		}
	}
	waitHeld(t, k.f, slots)
	letThrough()

	var id string
	var told []*httptest.ResponseRecorder
	for range slots + 1 {
		rec := testsupport.Await(t, "a deploy", answers)
		if rec.Code != http.StatusAccepted {
			told = append(told, rec)
			continue
		}
		if id != "" {
			t.Fatalf("two deploys answered 202: %s and %s", id, rec.Body)
		}
		id = assertAccepted(t, rec)
	}
	if id == "" || len(told) != slots {
		t.Fatalf("job %q and %d other answers, want one 202 and %d", id, len(told), slots)
	}
	// The refused ones send it again, as a 429 asks.
	for range n - 1 - slots {
		told = append(told, k.f.call(t, req))
	}
	for _, rec := range told {
		assertKeyRunning(t, rec, id)
	}
	if revs := k.f.revisions(t, k.st.ID); len(revs) != 1 {
		t.Errorf("revisions = %+v, want one", revs)
	}
	if _, ok := k.f.stackLocks.Held(k.e.ID); !ok {
		t.Error("the deploy holds no lock while it runs")
	}
	open()
	k.f.awaitDeploy(t, id)
	assertNoLock(t, k.f, k.e.ID)
	if rec := k.f.call(t, req); rec.Code != http.StatusOK || rec.Header().Get("Idempotency-Replayed") != "true" {
		t.Errorf("after the end: %d %s, want a replayed 200", rec.Code, rec.Body)
	}
	if rows, held := k.f.tableRows(t, "jobs"), len(k.f.jobHub.List(func(jobs.Job) bool { return true })); rows != 1 || held != 1 {
		t.Errorf("%d jobs on record and %d in the hub, want one", rows, held)
	}
	if n := len(entered); n != 0 {
		t.Errorf("%d more deploys reached their job's start, want none", n)
	}
	if n := k.f.jobWaits.Held(); n != 0 {
		t.Errorf("Held() = %d, want 0", n)
	}
}
