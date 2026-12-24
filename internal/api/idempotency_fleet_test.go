// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The Idempotency-Key on the fleet update run, where one key covers a job in every environment (plan 49-13, JOB-03: D-18,
// D-36). The fleet route is open to everybody and judges each environment, so a repeat is judged for each again.

// partRecord is the record of jobs, which cannot record the start of a job of the environment in bad.
type partRecord struct {
	*jobstore.Store
	bad envRecord
	// recorded, when set, is called once a job's start is on record.
	recorded func()
}

func (p *partRecord) Started(ctx context.Context, j jobs.Job) error {
	if err := p.bad.Started(ctx, j); err != nil {
		return err
	}
	err := p.Store.Started(ctx, j)
	if err == nil && p.recorded != nil {
		p.recorded()
	}
	return err
}

// keyedFleet is heldFleet of two environments whose jobs and keys are recorded, with olive, who is Operator of both.
type keyedFleet struct {
	f       *agentFix
	a, b    string
	release []func()
	record  *partRecord
	// session and token are olive's two ways of sending a request of the fleet run.
	session, token authReq
}

func newKeyedFleet(t *testing.T, tunes ...func(*envFix)) *keyedFleet {
	t.Helper()
	k := &keyedFleet{}
	f, envIDs, _, release := heldFleet(t, 2, func(f *envFix) {
		record := jobstore.New(f.st, time.Now, slog.New(slog.DiscardHandler))
		k.record = &partRecord{Store: record}
		f.jobHub = jobs.New(jobs.Options{Store: k.record})
		t.Cleanup(f.jobHub.Close)
		f.jobRecord, f.jobNow = record, time.Now
		for _, tune := range tunes {
			tune(f)
		}
	})
	k.f, k.a, k.b, k.release = f, envIDs[0], envIDs[1], release
	f.addUser(t, "olive", false)
	for _, id := range envIDs {
		f.addEnvRole(t, "olive", id, "operator")
	}
	_, secret := mintModeToken(t, f.authFixture, "olive", "write")
	k.token = authReq{method: http.MethodPost, path: "/api/fleet/updates/run", headers: map[string]string{"Authorization": "Bearer " + secret}}
	cookie, csrf := f.signIn(t, "olive", false)
	k.session = authReq{method: http.MethodPost, path: "/api/fleet/updates/run", cookie: cookie, csrf: csrf}
	return k
}

// items are the workload of each environment with an update on offer, then one in each that is not there and one of an
// environment that does not exist.
func (k *keyedFleet) items() []map[string]any {
	return []map[string]any{
		bulkItem(k.a, "container", "app", nil), bulkItem(k.b, "service", "web", nil),
		bulkItem(k.a, "container", "ghost-a", nil), bulkItem(k.b, "service", "ghost-b", nil),
		bulkItem("env-none", "service", "web", nil),
	}
}

func (k *keyedFleet) send(t *testing.T, from authReq, key string, items ...map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	from.body = bulkBody(items...)
	return k.f.call(t, keyed(from, key))
}

// start sends the items under the key and requires a job in each environment.
func (k *keyedFleet) start(t *testing.T, from authReq, key string) (first *httptest.ResponseRecorder, jobA, jobB string) {
	t.Helper()
	first = k.send(t, from, key, k.items()...)
	if first.Code != http.StatusAccepted || first.Header().Get("Idempotency-Replayed") != "" {
		t.Fatalf("first run: %d %v %s, want 202 without the replay header", first.Code, first.Header(), first.Body)
	}
	ans := decode[bulkAnswer](t, &envRec{first.Code, first.Body.Bytes(), ""})
	if len(ans.Jobs) != 2 || len(ans.Skipped) != 3 {
		t.Fatalf("first run = %s, want two jobs and three workloads skipped", first.Body)
	}
	return first, ans.jobOf(t, k.a), ans.jobOf(t, k.b)
}

// ended releases the environment and waits for its job to end.
func (k *keyedFleet) ended(t *testing.T, env int, id string) {
	t.Helper()
	k.release[env]()
	if _, err := k.f.jobHub.Wait(testsupport.Context(t), id); err != nil {
		t.Fatalf("job %s: %v", id, err)
	}
}

func (k *keyedFleet) loseEnv(t *testing.T, envID string) {
	t.Helper()
	res, err := k.f.st.Write.Exec(`DELETE FROM role_assignments WHERE principal_type = 'user' AND principal_id = 'id-olive' AND env_id = ?`, envID)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("%d roles removed, want one", n)
	}
}

type fleetJobRef struct {
	EnvID     string `json:"envId"`
	JobID     string `json:"jobId"`
	StatusURL string `json:"statusUrl"`
}

// ref is how a repeat names a job of an environment.
func ref(envID, jobID string) fleetJobRef { return fleetJobRef{envID, jobID, "/api/jobs/" + jobID} }

// assertFleetRunning requires the 409 of a repeated run that names exactly these jobs, in any order.
func assertFleetRunning(t *testing.T, rec *httptest.ResponseRecorder, want ...fleetJobRef) {
	t.Helper()
	if rec.Code != http.StatusConflict || problemType(t, rec) != "job_running" {
		t.Fatalf("repeat: %d %s, want 409 job_running", rec.Code, rec.Body)
	}
	var got struct {
		JobID     string        `json:"jobId"`
		StatusURL string        `json:"statusUrl"`
		Jobs      []fleetJobRef `json:"jobs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	byEnv := func(x, y fleetJobRef) int { return strings.Compare(x.EnvID, y.EnvID) }
	slices.SortFunc(got.Jobs, byEnv)
	slices.SortFunc(want, byEnv)
	if !slices.Equal(got.Jobs, want) || got.JobID != "" || got.StatusURL != "" {
		t.Errorf("409 = %s, want in jobs %+v and no jobId", rec.Body, want)
	}
	h := rec.Header()
	if h.Get("Location") != "" || h.Get("Retry-After") != "2" || h.Get("Idempotency-Replayed") != "true" || h.Get("Cache-Control") != "no-store" {
		t.Errorf("headers = %v, want Retry-After, Idempotency-Replayed and no Location", h)
	}
}

// replayOfFleet requires the 200 of a repeated run and returns it.
func replayOfFleet(t *testing.T, rec *httptest.ResponseRecorder) bulkAnswer {
	t.Helper()
	h := rec.Header()
	if rec.Code != http.StatusOK || h.Get("Idempotency-Replayed") != "true" {
		t.Fatalf("repeat: %d %v %s, want a replayed 200", rec.Code, h, rec.Body)
	}
	if h.Get("Retry-After") != "" || h.Get("Location") != "" || h.Get("Cache-Control") != "no-store" {
		t.Errorf("headers = %v, want no-store and neither Retry-After nor Location: nothing is left to poll", h)
	}
	var raw struct {
		Jobs    []fleetJobRef     `json:"jobs"`
		Skipped []json.RawMessage `json:"skipped"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if raw.Jobs == nil || raw.Skipped == nil {
		t.Errorf("repeat = %s, want jobs and skipped as lists, never null", rec.Body)
	}
	for _, j := range raw.Jobs {
		if j != ref(j.EnvID, j.JobID) {
			t.Errorf("job = %+v, want its statusUrl", j)
		}
	}
	return decode[bulkAnswer](t, &envRec{rec.Code, rec.Body.Bytes(), ""})
}

func sameJSON(t *testing.T, a, b []byte) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &y); err != nil {
		t.Fatal(err)
	}
	return reflect.DeepEqual(x, y)
}

// A run sent again starts nothing: 409 naming both jobs while either runs, then the first answer (D-17, D-18).
func TestIdempotencyFleetRunSentAgain(t *testing.T) {
	t.Parallel()
	k := newKeyedFleet(t)
	first, jobA, jobB := k.start(t, k.session, "nightly")
	both := []fleetJobRef{ref(k.a, jobA), ref(k.b, jobB)}

	assertFleetRunning(t, k.send(t, k.session, "nightly", k.items()...), slices.Clone(both)...)
	if rec := k.send(t, k.session, "nightly", k.items()[:2]...); rec.Code != http.StatusUnprocessableEntity || problemType(t, rec) != "idempotency_key_mismatch" {
		t.Errorf("another selection under the key: %d %s, want 422 idempotency_key_mismatch", rec.Code, rec.Body)
	}
	if rec := k.send(t, k.session, "two words", k.items()...); rec.Code != http.StatusBadRequest || problemType(t, rec) != "idempotency_key_invalid" {
		t.Errorf("a key with a space: %d %s, want 400 idempotency_key_invalid", rec.Code, rec.Body)
	}
	k.ended(t, 0, jobA)
	assertFleetRunning(t, k.send(t, k.session, "nightly", k.items()...), slices.Clone(both)...)
	k.ended(t, 1, jobB)

	audits, runs := k.f.auditCount(t), k.f.countRows(t, "image_update_runs")
	for range 2 {
		rec := k.send(t, k.session, "nightly", k.items()...)
		replayOfFleet(t, rec)
		// The selection is not judged again: judged now, the two updated workloads would be skipped.
		if !sameJSON(t, first.Body.Bytes(), rec.Body.Bytes()) {
			t.Errorf("the repeat = %s\nwant the first answer: %s", rec.Body, first.Body)
		}
	}
	if n := k.f.countRows(t, "jobs"); n != 2 {
		t.Errorf("%d jobs on record, want the two of the first run", n)
	}
	if a, r := k.f.auditCount(t), k.f.countRows(t, "image_update_runs"); a != audits || r != runs {
		t.Errorf("%d audit rows and %d update runs after the repeats, want %d and %d", a, r, audits, runs)
	}
}

// A run that started nothing keeps no key: the same request is judged again.
func TestIdempotencyFleetRunThatStartedNothing(t *testing.T) {
	t.Parallel()
	k := newKeyedFleet(t)
	items := k.items()[:2]
	var free []func()
	for _, id := range []string{k.a, k.b} {
		release, _, ok := k.f.stackLocks.TryAcquire(id, stackops.Holder{Kind: stackops.HolderKindImageUpdate})
		if !ok {
			t.Fatalf("the lock of %s is taken", id)
		}
		free = append(free, release)
	}
	for range 2 {
		rec := k.send(t, k.session, "later", items...)
		if rec.Code != http.StatusOK || rec.Header().Get("Idempotency-Replayed") != "" {
			t.Fatalf("a run with every environment locked: %d %v %s, want 200 judged now", rec.Code, rec.Header(), rec.Body)
		}
	}
	if n := k.f.countRows(t, "idempotency_keys"); n != 0 {
		t.Errorf("%d keys on record, want none", n)
	}
	for _, release := range free {
		release()
	}
	rec := k.send(t, k.session, "later", items...)
	if rec.Code != http.StatusAccepted || rec.Header().Get("Idempotency-Replayed") != "" || k.f.countRows(t, "jobs") != 2 {
		t.Errorf("once the locks are free: %d %s, want 202 with two jobs", rec.Code, rec.Body)
	}
}

// One environment whose job could not be recorded leaves the run with a key and a first answer: the repeat does not start it.
func TestIdempotencyFleetRunRecordedInPart(t *testing.T) {
	t.Parallel()
	k := newKeyedFleet(t)
	k.record.bad.bad.Store(k.b)
	items := k.items()[:2]
	first := k.send(t, k.token, "part", items...)
	if first.Code != http.StatusAccepted {
		t.Fatalf("%d %s, want 202", first.Code, first.Body)
	}
	ans := decode[bulkAnswer](t, &envRec{first.Code, first.Body.Bytes(), ""})
	if len(ans.Jobs) != 1 || len(ans.Skipped) != 1 || ans.Skipped[0].Reason != "jobs_unavailable" {
		t.Fatalf("answer = %s, want one job and one workload jobs_unavailable", first.Body)
	}
	jobA := ans.jobOf(t, k.a)
	k.record.bad.bad.Store("")

	assertFleetRunning(t, k.send(t, k.token, "part", items...), ref(k.a, jobA))
	k.ended(t, 0, jobA)
	rec := k.send(t, k.token, "part", items...)
	replayOfFleet(t, rec)
	if !sameJSON(t, first.Body.Bytes(), rec.Body.Bytes()) {
		t.Errorf("the repeat = %s\nwant the first answer: %s", rec.Body, first.Body)
	}
	if h, held := k.f.stackLocks.Held(k.b); held || k.f.countRows(t, "jobs") != 1 {
		t.Errorf("the repeat started the other environment: lock %+v, %d jobs", h, k.f.countRows(t, "jobs"))
	}
}

// A process that died after the first job was recorded left no answer and no second job: the repeat answers for the one that
// is there (D-36).
func TestIdempotencyFleetRunCutShort(t *testing.T) {
	t.Parallel()
	k := newKeyedFleet(t)
	_, jobA, _ := k.start(t, k.session, "cut")
	// What such a death leaves: the first job's row and the key, written together, and nothing after them.
	for _, q := range []string{`DELETE FROM jobs WHERE id != '` + jobA + `'`, `UPDATE idempotency_keys SET answer = NULL`} {
		if _, err := k.f.st.Write.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	assertFleetRunning(t, k.send(t, k.session, "cut", k.items()...), ref(k.a, jobA))
	k.ended(t, 0, jobA)
	rec := k.send(t, k.session, "cut", k.items()...)
	ans := replayOfFleet(t, rec)
	if ans.BulkID != "" || len(ans.Jobs) != 1 || ans.jobOf(t, k.a) != jobA || len(ans.Skipped) != 0 {
		t.Errorf("repeat without a first answer = %s, want the one job, an empty bulkId and nothing skipped", rec.Body)
	}
	if n := k.f.countRows(t, "jobs"); n != 1 {
		t.Errorf("%d jobs on record, want one: the repeat starts nothing", n)
	}
}

// A repeat says nothing of an environment the caller can no longer see: not its job, running or ended, nor what was skipped
// there. The run still reads as running while a job of it runs (D-18), and a skip that says no_permission stays, as that is
// what one who cannot see the environment is told.
func TestIdempotencyFleetRepeatByOneWhoLostAnEnvironment(t *testing.T) {
	t.Parallel()
	for _, sender := range []string{"session", "token"} {
		t.Run(sender, func(t *testing.T) {
			t.Parallel()
			k := newKeyedFleet(t)
			from := k.session
			if sender == "token" {
				from = k.token
			}
			_, jobA, jobB := k.start(t, from, "lost")
			// silent fails when the answer names environment B, its job or its workload.
			silent := func(rec *httptest.ResponseRecorder) {
				t.Helper()
				for _, word := range []string{k.b, jobB, "ghost-b"} {
					if strings.Contains(rec.Body.String(), word) {
						t.Errorf("the repeat names %q of the lost environment: %s", word, rec.Body)
					}
				}
			}
			repeat := func() *httptest.ResponseRecorder {
				t.Helper()
				rec := k.send(t, from, "lost", k.items()...)
				silent(rec)
				return rec
			}

			k.loseEnv(t, k.b)
			assertFleetRunning(t, repeat(), ref(k.a, jobA))
			k.loseEnv(t, k.a)
			assertFleetRunning(t, repeat())
			k.f.addEnvRole(t, "olive", k.a, "operator")
			// Only the job of the environment that can no longer be seen still runs.
			k.ended(t, 0, jobA)
			assertFleetRunning(t, repeat(), ref(k.a, jobA))
			k.ended(t, 1, jobB)

			// shows requires the 200 with the job of A or none, and these reasons by workload.
			shows := func(withA bool, reasons ...string) {
				t.Helper()
				rec := repeat()
				ans := replayOfFleet(t, rec)
				var got []string
				for _, s := range ans.Skipped {
					got = append(got, s.EnvID+" "+s.Name+" "+s.Reason)
				}
				slices.Sort(got)
				slices.Sort(reasons)
				if !slices.Equal(got, reasons) {
					t.Errorf("skipped = %v, want %v", got, reasons)
				}
				if withA && (len(ans.Jobs) != 1 || ans.jobOf(t, k.a) != jobA) {
					t.Errorf("jobs = %s, want the job of the environment still seen", rec.Body)
				}
				if !withA && (len(ans.Jobs) != 0 || strings.Contains(rec.Body.String(), jobA) || strings.Contains(rec.Body.String(), "ghost-a")) {
					t.Errorf("repeat = %s, want no job and nothing of the first environment", rec.Body)
				}
			}
			shows(true, k.a+" ghost-a not_selectable", "env-none web no_permission")

			// Without a first answer the jobs come from their rows, and are judged the same.
			if _, err := k.f.st.Write.Exec(`UPDATE idempotency_keys SET answer = NULL`); err != nil {
				t.Fatal(err)
			}
			shows(true)
			k.loseEnv(t, k.a)
			shows(false)
		})
	}
}

// Runs sent at the same moment with one key start the jobs of one (D-19).
func TestIdempotencyFleetRunsAtOnce(t *testing.T) {
	t.Parallel()
	k := newKeyedFleet(t)
	const n = 8
	begin := make(chan struct{})
	answers := make(chan *httptest.ResponseRecorder, n)
	req := k.session
	req.body = bulkBody(k.items()...)
	for range n {
		go func() {
			<-begin
			answers <- k.f.do(t, k.f.h, keyed(req, "at-once"))
		}()
	}
	close(begin)
	codes := map[int]int{}
	for range n {
		codes[testsupport.Await(t, "a run", answers).Code]++
	}
	if codes[http.StatusAccepted] != 1 || codes[http.StatusConflict] != n-1 {
		t.Errorf("answers by status = %v, want one 202 and %d 409", codes, n-1)
	}
	if rows, held := k.f.countRows(t, "jobs"), len(k.f.allJobs()); rows != 2 || held != 2 {
		t.Errorf("%d jobs on record and %d in the hub, want the two of one run", rows, held)
	}
}

// A repeat of a fleet run whose environments cannot be judged is a 503 that still says it is a repeat.
func TestIdempotencyFleetRepeatThatCannotBeJudged(t *testing.T) {
	t.Parallel()
	k := newKeyedFleet(t)
	k.start(t, k.session, "blind")
	if _, err := k.f.st.Write.Exec(`ALTER TABLE role_assignments RENAME TO role_assignments_gone`); err != nil {
		t.Fatal(err)
	}
	rec := k.send(t, k.session, "blind", k.items()...)
	if rec.Code != http.StatusServiceUnavailable || problemType(t, rec) != "jobs_unavailable" {
		t.Fatalf("repeat: %d %s, want 503 jobs_unavailable", rec.Code, rec.Body)
	}
	h := rec.Header()
	if !slices.Equal(h.Values("Idempotency-Replayed"), []string{"true"}) || !slices.Equal(h.Values("Cache-Control"), []string{"no-store"}) {
		t.Errorf("headers = %v, want one Idempotency-Replayed and one no-store", h)
	}
}
