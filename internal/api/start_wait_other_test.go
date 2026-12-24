// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/janitor"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/stackops/stackopstest"
	"github.com/ianglennon/tierplan/internal/vulnscan"
)

// The waiting start on scans, janitor runs and service create and change (plan 49-10, D-11, D-12, D-22 to D-24). The
// starts that may need no job answer as before when none was started.

func TestStartWaitScanAnswersTheFinishedJob(t *testing.T) {
	t.Parallel()
	f := newScanJobsFix(t)
	c := f.cookies["operator"]
	op := &roleCaller{f: &envFix{authFixture: f.authFixture}, t: t, cookie: c[0], csrf: c[1]}

	rec := f.call(t, authReq{method: http.MethodPost, path: "/api/env/" + f.envA + "/vulns/scan" + waitQuery, cookie: c[0], csrf: c[1], body: `{"all":true}`})
	_, job := assertStartWaited(t, op, rec, vulnscan.JobKind)
	if job.State != jobs.JobDone || len(job.Items) != 1 || job.Items[0].State != jobs.ItemDone {
		t.Errorf("job = %+v, want a done scan of one image", job)
	}
	if n := f.jobWaits.Held(); n != 0 {
		t.Errorf("Held() = %d, want 0", n)
	}
}

// A scan start that is refused because it could not be recorded, or because its token has the most jobs running, gives the
// person's 10 second slot back: the next start goes through at once.
func TestStartWaitScanRefusedKeepsTheInterval(t *testing.T) {
	t.Parallel()
	start := func(t *testing.T, f *scanJobsFix, headers map[string]string, cookie, csrf, query string) *httptest.ResponseRecorder {
		t.Helper()
		return f.call(t, authReq{method: http.MethodPost, path: "/api/env/" + f.envA + "/vulns/scan" + query, cookie: cookie, csrf: csrf,
			headers: headers, body: `{"all":true}`})
	}

	t.Run("not recorded", func(t *testing.T) {
		t.Parallel()
		f := newScanJobsFix(t)
		record := &flakyRecord{}
		f.hub = jobs.New(jobs.Options{Store: record})
		t.Cleanup(f.hub.Close)
		f.jobHub, f.starter.hub, f.vulnscan.Jobs = f.hub, f.hub, f.hub
		f.h = f.build(t)
		c := f.cookies["operator"]

		record.fail.Store(true)
		for _, query := range []string{"", "?wait=true"} {
			rec := start(t, f, nil, c[0], c[1], query)
			if rec.Code != http.StatusServiceUnavailable || problemType(t, rec) != "jobs_unavailable" || rec.Header().Get("Retry-After") != "2" {
				t.Fatalf("%q: %d %v %s, want 503 jobs_unavailable with Retry-After 2", query, rec.Code, rec.Header(), rec.Body)
			}
			if got := problemDetail(t, rec); got != notRecordedDetail {
				t.Errorf("%q: detail = %q, want %q", query, got, notRecordedDetail)
			}
		}
		if n := f.jobWaits.Held(); n != 0 {
			t.Errorf("Held() = %d, want 0", n)
		}
		record.fail.Store(false)
		if rec := start(t, f, nil, c[0], c[1], ""); rec.Code != http.StatusAccepted {
			t.Errorf("the start right after the refusals = %d %s, want 202: a refused start used up the slot", rec.Code, rec.Body)
		}
	})

	t.Run("the token's limit", func(t *testing.T) {
		t.Parallel()
		f := newScanJobsFix(t)
		c := f.cookies["operator"]
		tokenID, secret := mintModeToken(t, f.authFixture, "operator", "write")
		fillTokensCap(t, f.hub, f.envA, "user:id-operator", tokenID)

		rec := start(t, f, map[string]string{"Authorization": "Bearer " + secret}, "", "", "")
		assertRefusedAtCap(t, rec, "too_many_scans")
		if !strings.Contains(rec.Body.String(), "API token") {
			t.Errorf("body = %s, want it to say the limit is the token's", rec.Body)
		}
		if rec := start(t, f, nil, c[0], c[1], ""); rec.Code != http.StatusAccepted {
			t.Errorf("the start right after the refusal = %d %s, want 202: a refused start used up the slot", rec.Code, rec.Body)
		}
	})
}

// janitorWait is Clean now as the fixture's instance admin, waiting for the job.
func janitorWait(t *testing.T, s *swarmFix, body, query string) *httptest.ResponseRecorder {
	t.Helper()
	return s.call(t, authReq{method: http.MethodPost, path: "/api/env/" + s.env.ID + "/janitor/runs" + query, body: body, cookie: s.cookie, csrf: s.csrf})
}

func TestStartWaitJanitorRunAnswersTheFinishedJob(t *testing.T) {
	t.Parallel()
	s := janitorSwarm(t, onWorker(exitedSlot(5)), nil)
	_, preview := s.previewJanitor(t)

	rec := janitorWait(t, s, tick(preview.Items[0]), waitQuery)
	_, job := assertStartWaited(t, &roleCaller{f: s.envFix, t: t, cookie: s.cookie, csrf: s.csrf}, rec, janitor.JobKind)
	var started janitorStarted
	if err := json.Unmarshal(rec.Body.Bytes(), &started); err != nil {
		t.Fatal(err)
	}
	if started.RunID == "" {
		t.Errorf("the 200 = %s, want the run's ID too", rec.Body)
	}
	if job.State != jobs.JobDone || len(job.Items) != 1 || job.Items[0].State != jobs.ItemDone {
		t.Errorf("job = %+v, want a done run of one removal", job)
	}
	assertNoLock(t, s.envFix, s.env.ID)
}

// janitorTraces is how many rows the run history and the audit log hold of janitor runs.
func janitorTraces(t *testing.T, s *swarmFix) int {
	t.Helper()
	return s.count(t, `SELECT COUNT(*) FROM janitor_runs`) + s.count(t, `SELECT COUNT(*) FROM audit_log WHERE action = ?`, audit.ActionJanitorCleaned)
}

// A Clean now refused because it could not be recorded, or because its token has the most jobs running, leaves nothing in
// the run history or the audit log, and the environment's lock free.
func TestJanitorRunRefusedStartLeavesNothing(t *testing.T) {
	t.Parallel()

	t.Run("not recorded", func(t *testing.T) {
		t.Parallel()
		s := janitorSwarm(t, onWorker(exitedSlot(5)), nil)
		record := &flakyRecord{}
		s.jobHub = jobs.New(jobs.Options{Store: record})
		t.Cleanup(s.jobHub.Close)
		s.h = s.build(t)
		_, preview := s.previewJanitor(t)

		record.fail.Store(true)
		for _, query := range []string{"", "?wait=true"} {
			rec := janitorWait(t, s, tick(preview.Items[0]), query)
			if rec.Code != http.StatusServiceUnavailable || problemType(t, rec) != "jobs_unavailable" || rec.Header().Get("Retry-After") != "2" {
				t.Fatalf("%q: %d %v %s, want 503 jobs_unavailable with Retry-After 2", query, rec.Code, rec.Header(), rec.Body)
			}
			if got := problemDetail(t, rec); got != notRecordedDetail {
				t.Errorf("%q: detail = %q, want %q", query, got, notRecordedDetail)
			}
		}
		if n := janitorTraces(t, s); n != 0 {
			t.Errorf("a refused run left %d rows in the run history and the audit log, want none", n)
		}
		assertNoLock(t, s.envFix, s.env.ID)
		if got := s.containerDeletes(); len(got) != 0 {
			t.Errorf("a refused run removed %v", got)
		}
		record.fail.Store(false)
		if rec := janitorWait(t, s, tick(preview.Items[0]), waitQuery); rec.Code != http.StatusOK {
			t.Errorf("Clean now once it can be recorded: %d %s, want 200", rec.Code, rec.Body)
		}
	})

	t.Run("the token's limit", func(t *testing.T) {
		t.Parallel()
		s := janitorSwarm(t, onWorker(exitedSlot(5)), nil)
		_, preview := s.previewJanitor(t)
		s.addUser(t, "ada", false)
		s.addEnvRole(t, "ada", s.env.ID, "admin")
		tokenID, secret := mintModeToken(t, s.authFixture, "ada", "write")
		fillTokensCap(t, s.jobHub, s.env.ID, "user:id-ada", tokenID)

		rec := s.call(t, authReq{method: http.MethodPost, path: "/api/env/" + s.env.ID + "/janitor/runs", body: tick(preview.Items[0]),
			headers: map[string]string{"Authorization": "Bearer " + secret}})
		assertRefusedAtCap(t, rec, "too_many_jobs")
		if !strings.Contains(rec.Body.String(), "API token") {
			t.Errorf("body = %s, want it to say the limit is the token's", rec.Body)
		}
		if n := janitorTraces(t, s); n != 0 {
			t.Errorf("a refused run left %d rows in the run history and the audit log, want none", n)
		}
		assertNoLock(t, s.envFix, s.env.ID)
		if got := s.containerDeletes(); len(got) != 0 {
			t.Errorf("a refused run removed %v", got)
		}
	})
}

// serviceImageChange is an apply of svc-api that switches its image, as the Operator op sees the spec.
func serviceImageChange(op *roleCaller) string {
	_, body := op.maskedSpec("svc-api", func(spec map[string]any) {
		containerSpecOf(spec)["Image"] = "localhost:5000/app/api:2"
	})
	return body
}

// A service create or change whose image has to be scanned answers with the ended job, and in it the starter's own result, as
// the job route gives it to the starter.
func TestStartWaitService(t *testing.T) {
	t.Parallel()

	t.Run("create", func(t *testing.T) {
		t.Parallel()
		f, e := gatedServiceEnv(t, stackopstest.NewFakeScanGate(), editableService(nil))
		admin := f.caller(t, e, "envadmin-1", "admin")

		rec := admin.do(http.MethodPost, "services"+waitQuery, chatBody(t, nil, nil))
		_, job := assertStartWaited(t, admin, rec, "service_write")
		if job.State != jobs.JobDone {
			t.Errorf("job = %+v, want done", job)
		}
		if !strings.Contains(rec.Body.String(), `"body":`) {
			t.Errorf("the 200 = %s, want the write's result in the job", rec.Body)
		}
		assertNoLock(t, f, e.ID)
	})

	t.Run("apply", func(t *testing.T) {
		t.Parallel()
		f, e := gatedServiceEnv(t, stackopstest.NewFakeScanGate(), editableService(nil))
		op := f.caller(t, e, "operator-1", "operator")

		rec := op.do(http.MethodPost, "services/svc-api/apply"+waitQuery, serviceImageChange(op))
		_, job := assertStartWaited(t, op, rec, "service_write")
		if job.State != jobs.JobDone {
			t.Errorf("job = %+v, want done", job)
		}
		if n := len(f.fake.ServiceUpdates()); n != 1 {
			t.Errorf("service updates = %d, want the one the job made", n)
		}
		assertNoLock(t, f, e.ID)
	})

	// A job that failed is a 200 too, and the starter reads Docker's words in it (D-12).
	t.Run("a create Docker refuses", func(t *testing.T) {
		t.Parallel()
		gate := stackopstest.NewFakeScanGate()
		cfg := engineHolding([]string{chatImageRef}, editableService(nil))
		cfg.ServiceCreateError = "the manager refuses this spec"
		f, e := gatedServiceEnvOf(t, gate, nil, cfg)
		admin := f.caller(t, e, "envadmin-1", "admin")

		rec := admin.do(http.MethodPost, "services"+waitQuery, chatBody(t, nil, nil))
		_, job := assertStartWaited(t, admin, rec, "service_write")
		if job.State == jobs.JobDone || job.State == jobs.JobRunning {
			t.Errorf("job.state = %q, want it ended without success", job.State)
		}
		for _, want := range []string{`"problem":`, "the manager refuses this spec"} {
			if !strings.Contains(rec.Body.String(), want) {
				t.Errorf("the 200 = %s, want it to hold %q", rec.Body, want)
			}
		}
	})
}

// A create or change that needs no job answers as without wait: at once, with no job and no status link.
func TestStartWaitServiceWithoutAJobAnswersAsWithout(t *testing.T) {
	t.Parallel()

	t.Run("create", func(t *testing.T) {
		t.Parallel()
		gate := stackopstest.NewFakeScanGate()
		gate.PolicyAnswer = stackops.GatePolicy{Gated: false, Skip: stackops.SkipAgentNeeded}
		f, e := gatedServiceEnv(t, gate, editableService(nil))
		admin := f.caller(t, e, "envadmin-1", "admin")

		rec := admin.do(http.MethodPost, "services"+waitQuery, chatBody(t, nil, nil))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create: %d %s, want 201", rec.Code, rec.Body)
		}
		assertNoLink(t, rec.Header(), rec.Body.Bytes())
		assertNoKey(t, rec, "job", "jobId")
		if n := f.jobWaits.Held(); n != 0 {
			t.Errorf("Held() = %d, want 0", n)
		}
	})

	t.Run("apply", func(t *testing.T) {
		t.Parallel()
		gate := stackopstest.NewFakeScanGate()
		f, e := gatedServiceEnv(t, gate, editableService(nil))
		op := f.caller(t, e, "operator-1", "operator")
		_, body := op.maskedSpec("svc-api", func(spec map[string]any) {
			containerSpecOf(spec)["Env"] = []any{"DB=<hidden>", "LEVEL=debug"}
		})

		rec := op.do(http.MethodPost, "services/svc-api/apply"+waitQuery, body)
		wantSyncApply(t, f, gate, rec)
		assertNoLink(t, rec.Header(), rec.Body.Bytes())
		assertNoKey(t, rec, "job", "jobId")
		if n := f.jobWaits.Held(); n != 0 {
			t.Errorf("Held() = %d, want 0", n)
		}
	})
}

// assertNoKey requires a body that has none of the keys.
func assertNoKey(t *testing.T, rec *httptest.ResponseRecorder, keys ...string) {
	t.Helper()
	got := answerOf[map[string]json.RawMessage](t, rec)
	for _, k := range keys {
		if _, ok := got[k]; ok {
			t.Errorf("answer %s carries %q, want none when no job started", rec.Body, k)
		}
	}
}
