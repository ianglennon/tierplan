// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/jobs"
)

// The cap answers of the start routes carry Retry-After (Phase 43, D-26); the scan interval answer does not.

// fillOwnersCap starts five jobs of the owner on the hub, each waiting on its context, so the owner is at
// the cap of running jobs. The hub's Close at test end cancels them.
func fillOwnersCap(t *testing.T, hub *jobs.Hub, envID, owner string) {
	t.Helper()
	for range 5 {
		if _, err := hub.Start(jobs.Spec{Kind: "pull", EnvID: envID, Owner: owner}, func(ctx context.Context, _ *jobs.Reporter) { <-ctx.Done() }); err != nil {
			t.Fatalf("starting a job to fill the cap: %v", err)
		}
	}
}

// assertRefusedAtCap requires the answer to be a 429 of the problem type with Retry-After 2 and no Location.
func assertRefusedAtCap(t *testing.T, rec *httptest.ResponseRecorder, ptype string) {
	t.Helper()
	if rec.Code != http.StatusTooManyRequests || problemType(t, rec) != ptype {
		t.Fatalf("at the cap: %d %s, want 429 %s", rec.Code, rec.Body, ptype)
	}
	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Errorf("Retry-After = %q, want 2", got)
	}
	if _, ok := rec.Header()["Location"]; ok {
		t.Errorf("Location = %q, want none on a refused start", rec.Header().Get("Location"))
	}
}

func TestJobCapRetryAfter(t *testing.T) {
	t.Parallel()

	t.Run("pulls", func(t *testing.T) {
		t.Parallel()
		f, e := dashEnv(t, dockertest.FakeConfig{Hostname: "node-1"})
		f.addEnvUser(t, "operator-1", e.ID, "operator")
		_, write := mintModeToken(t, f.authFixture, "operator-1", "write")
		awaitOnline(t, f.mon, e.ID)
		fillOwnersCap(t, f.jobHub, e.ID, "user:id-operator-1")

		rec := f.bearerDo(t, write, http.MethodPost, "/api/env/"+e.ID+"/images/pull", `{"ref":"busybox:1.36"}`)
		assertRefusedAtCap(t, rec, "too_many_pulls")
	})

	t.Run("scans", func(t *testing.T) {
		t.Parallel()
		f := newScanJobsFix(t)
		f.starter.mu.Lock()
		f.starter.err = jobs.ErrTooMany
		f.starter.mu.Unlock()
		c := f.cookies["operator"]

		rec := f.call(t, authReq{method: http.MethodPost, path: "/api/env/" + f.envA + "/vulns/scan", cookie: c[0], csrf: c[1], body: `{"all":true}`})
		assertRefusedAtCap(t, rec, "too_many_scans")
	})

	t.Run("janitor runs", func(t *testing.T) {
		t.Parallel()
		s := janitorSwarm(t, onWorker(exitedSlot(5)), nil)
		_, preview := s.previewJanitor(t)
		s.addUser(t, "ada", false)
		s.addEnvRole(t, "ada", s.env.ID, "admin")
		cookie, csrf := s.signIn(t, "ada", false)
		fillOwnersCap(t, s.jobHub, s.env.ID, "user:id-ada")

		rec := s.call(t, authReq{method: http.MethodPost, path: "/api/env/" + s.env.ID + "/janitor/runs", body: tick(preview.Items[0]), cookie: cookie, csrf: csrf})
		assertRefusedAtCap(t, rec, "too_many_jobs")
	})

	t.Run("scan interval untouched", func(t *testing.T) {
		t.Parallel()
		f := newScanJobsFix(t)
		c := f.cookies["operator"]
		start := func() *httptest.ResponseRecorder {
			return f.call(t, authReq{method: http.MethodPost, path: "/api/env/" + f.envA + "/vulns/scan", cookie: c[0], csrf: c[1], body: `{"all":true}`})
		}
		if rec := start(); rec.Code != http.StatusAccepted {
			t.Fatalf("first scan: %d %s, want 202", rec.Code, rec.Body)
		}
		rec := start()
		if rec.Code != http.StatusTooManyRequests || problemType(t, rec) != "too_many_requests" {
			t.Fatalf("second scan inside 10 seconds: %d %s, want 429 too_many_requests", rec.Code, rec.Body)
		}
		if _, ok := rec.Header()["Retry-After"]; ok {
			t.Errorf("Retry-After = %q, want none on the scan interval answer (D-26 leaves it alone)", rec.Header().Get("Retry-After"))
		}
	})
}
