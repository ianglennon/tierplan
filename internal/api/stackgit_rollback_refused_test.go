// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// A roll back pauses a git stack's automatic deploys only once it is under way (D-22). One that is refused as its job
// starts, whatever the reason, restored nothing, so the automatic deploys go on under their owner and nobody is told of a
// pause. The same roll back pauses them when it is accepted, before the answer is sent.
func TestRefusedRollbackKeepsAutoDeployOn(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		status int
		// refuse makes the next roll back of the owner fail as it starts, and returns what ends that.
		refuse func(t *testing.T, a *autoFix, record *flakyRecord, owner string) (allow func())
	}{
		"at the cap of running jobs": {http.StatusTooManyRequests, func(t *testing.T, a *autoFix, _ *flakyRecord, owner string) func() {
			t.Helper()
			fillOwnersCap(t, a.f.jobHub, a.env, "user:"+owner)
			return func() {
				for _, j := range a.f.jobHub.List(func(j jobs.Job) bool { return j.Kind == "pull" }) {
					if err := a.f.jobHub.Cancel(j.ID); err != nil {
						t.Fatal(err)
					}
					if _, err := a.f.jobHub.Wait(testsupport.Context(t), j.ID); err != nil {
						t.Fatal(err)
					}
				}
			}
		}},
		"the job cannot be recorded": {http.StatusServiceUnavailable, func(_ *testing.T, _ *autoFix, record *flakyRecord, _ string) func() {
			record.fail.Store(true)
			return func() { record.fail.Store(false) }
		}},
		"the deploy cannot be recorded": {http.StatusInternalServerError, func(t *testing.T, a *autoFix, _ *flakyRecord, _ string) func() {
			t.Helper()
			exec := func(q string) {
				if _, err := a.f.st.Write.Exec(q); err != nil {
					t.Fatal(err)
				}
			}
			exec(`CREATE TRIGGER no_deploys BEFORE INSERT ON stack_deploys BEGIN SELECT RAISE(ABORT, 'no deploys'); END`)
			return func() { exec(`DROP TRIGGER no_deploys`) }
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			record := &flakyRecord{}
			a := newDeployedAutoFixWith(t, func(f *envFix) {
				f.jobHub = jobs.New(jobs.Options{Store: record})
				t.Cleanup(f.jobHub.Close)
			})
			operator := a.f.asRoleOn(t, "u-operator", a.env, "operator")
			owner := a.userID(t, "u-operator")
			a.turnOn(t, operator)
			good, ok, err := a.stackRepo().GoodRevisionInfo(context.Background(), a.stackID)
			if err != nil || !ok {
				t.Fatalf("the deployed revision: %v, %v", ok, err)
			}
			rollBack := func() (int, string) {
				rec := a.f.credCall(t, operator, http.MethodPost, "/api/env/"+a.env+"/"+rollbackPath(a.stackID), `{"revision":`+itoaT(good.Seq)+`}`)
				return rec.Code, rec.Body.String()
			}
			pauses := func() int {
				return a.f.count(t, `SELECT COUNT(*) FROM audit_log WHERE action = ?`, audit.ActionGitAutoDeployPaused)
			}

			allow := tc.refuse(t, a, record, owner)
			if code, body := rollBack(); code != tc.status {
				t.Fatalf("the refused roll back: %d %s, want %d", code, body, tc.status)
			}
			if got := a.readGit(t, a.admin, a.stackID); !got.AutoDeploy || got.Paused {
				t.Errorf("after a refused roll back git = %+v, want automatic deploys on and not paused", got)
			}
			if o, ok := a.owned(t); !ok || o.owner != owner {
				t.Errorf("the automation is owned by %+v (%v), want still by the operator", o, ok)
			}
			if n := pauses(); n != 0 {
				t.Errorf("%d audit rows of a pause, want none", n)
			}

			allow()
			// The job of the deploy that could not be recorded frees the environment as it ends.
			for _, j := range a.f.jobHub.List(func(jobs.Job) bool { return true }) {
				if _, err := a.f.jobHub.Wait(testsupport.Context(t), j.ID); err != nil {
					t.Fatal(err)
				}
			}
			if code, body := rollBack(); code != http.StatusAccepted {
				t.Fatalf("the roll back once it can start: %d %s, want 202", code, body)
			}
			if got := a.readGit(t, a.admin, a.stackID); got.AutoDeploy || !got.Paused || got.PausedReason != stackops.PausedRollback {
				t.Errorf("after a roll back git = %+v, want automatic deploys paused by it", got)
			}
			if n := pauses(); n != 1 {
				t.Errorf("%d audit rows of a pause, want one", n)
			}
		})
	}
}
