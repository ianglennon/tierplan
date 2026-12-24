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

// A cancel, a server stop or a panic that arrives while an accepted start is still being handled ends the operation's
// deploy row and revision like any other: the job never leaves them running (phase 49 review, IN-C1). A roll back's
// accepted hook is where the test acts.
func TestAcceptedStartCutDuringTheHookEndsItsRecord(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		// cut acts on the job from inside the hook, and answers a channel closed once a stopping hub is done, or nil.
		cut                   func(t *testing.T, hub *jobs.Hub, jobID string) chan struct{}
		job, deploy, revision string
		code                  int
	}{
		{name: "a cancel", job: jobs.JobCancelled, deploy: stackops.DeployCancelled, revision: stackops.OutcomeFailed, code: http.StatusAccepted,
			cut: func(t *testing.T, hub *jobs.Hub, jobID string) chan struct{} {
				if err := hub.Cancel(jobID); err != nil {
					t.Errorf("cancel: %v", err)
				}
				return nil
			}},
		{name: "a server stop", job: jobs.JobInterrupted, deploy: stackops.DeployCancelled, revision: stackops.OutcomeFailed, code: http.StatusAccepted,
			cut: func(t *testing.T, hub *jobs.Hub, _ string) chan struct{} {
				stopping := make(chan struct{})
				if _, err := hub.Start(jobs.Spec{Kind: "pull", Owner: "system:probe"}, func(ctx context.Context, _ *jobs.Reporter) {
					<-ctx.Done()
					close(stopping)
				}); err != nil {
					t.Error(err)
					return nil
				}
				closed := make(chan struct{})
				go func() {
					hub.Close() // waits for the job, which waits for this handler to go on
					close(closed)
				}()
				testsupport.Await(t, "the hub to cancel its jobs", stopping)
				return closed
			}},
		{name: "a panic", job: jobs.JobDone, deploy: stackops.DeployDone, revision: stackops.OutcomeGood, code: http.StatusInternalServerError,
			cut: func(*testing.T, *jobs.Hub, string) chan struct{} { panic("test: the hook panics") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var (
				f        *envFix
				jobID    string
				closed   chan struct{}
				deployed int // writes before the roll back
			)
			f, e := stackEnvTuned(t, func(fx *envFix) {
				fx.stackRolledBack = func(context.Context, stackops.Stack, stackops.Snapshot, audit.Actor) {
					running := fx.jobHub.List(func(j jobs.Job) bool { return !j.Finished() })
					if len(running) != 1 {
						t.Errorf("running jobs in the hook = %+v, want the roll back", running)
						return
					}
					jobID = running[0].ID
					closed = c.cut(t, fx.jobHub, jobID)
				}
			})
			admin := f.caller(t, e, "envadmin-1", "admin")
			op := f.caller(t, e, "operator-1", "operator")
			st := newStack(t, admin, "cut")
			f.deployGood(t, op, st.ID, composeWeb127)
			f.deployGood(t, op, st.ID, composeWeb128)
			deployed = len(f.fake.Writes())

			rec := op.do(http.MethodPost, rollbackPath(st.ID), "")
			if rec.Code != c.code {
				t.Fatalf("roll back: %d %s, want %d", rec.Code, rec.Body, c.code)
			}
			if closed != nil {
				testsupport.Await(t, "the hub to close", closed)
			}
			job, err := f.jobHub.Wait(testsupport.Context(t), jobID)
			if err != nil {
				t.Fatal(err)
			}
			if job.State != c.job {
				t.Errorf("job = %s, want %s: %+v", job.State, c.job, job.Items)
			}
			row, found, err := (stackops.Repo{Store: f.st, Vault: f.v}).LatestDeploy(context.Background(), st.ID)
			if err != nil || !found || row.State != c.deploy || row.JobID != jobID {
				t.Errorf("deploy row = %+v (found %v, %v), want the job's, %s", row, found, err, c.deploy)
			}
			if n := f.count(t, `SELECT COUNT(*) FROM stack_snapshots WHERE kind = 'revision' AND seq = 3 AND outcome = ?`, c.revision); n != 1 {
				t.Errorf("revision 3 does not read %s", c.revision)
			}
			if c.deploy == stackops.DeployCancelled && len(f.fake.Writes()) != deployed {
				t.Errorf("the engine was written to by a roll back that was cut before it began: %v", f.fake.Writes()[deployed:])
			}
			assertNoLock(t, f, e.ID)
		})
	}
}
