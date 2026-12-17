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
}
