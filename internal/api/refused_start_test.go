// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/ianglennon/tierplan/internal/gitsync"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// A stack start that is refused tried nothing, so it leaves the stack as it was: the history, the version a roll back
// offers and the revision the draft starts from (phase 49 review, CR-C1).

// stackView is what a refused start must not change: the history, the offered roll back and the draft's base.
type stackView struct {
	history, rollback string
	base              int64
}

func readStackView(t *testing.T, c *roleCaller, stackID string) stackView {
	t.Helper()
	get := func(path string) string {
		rec := c.do(http.MethodGet, path, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	var v stackView
	v.history = get("stacks/" + stackID + "/revisions")
	st := answerOf[rollbackStackAnswer](t, c.do(http.MethodGet, "stacks/"+stackID, ""))
	v.rollback = itoaT(st.Rollback.Revision) + " " + st.Rollback.DeployedBy
	v.base = answerOf[struct {
		BaseSeq int64 `json:"baseSeq"`
	}](t, c.do(http.MethodGet, "stacks/"+stackID+"/draft", "")).BaseSeq
	return v
}

// refusals are the ways a start is refused once the stack operation has its revision. arm makes the next start be refused
// and answers how to undo that; status is what the request then reads.
type refusal struct {
	name   string
	status int
	arm    func(t *testing.T, f *envFix, record *flakyRecord) (disarm func())
}

func refusals() []refusal {
	return []refusal{
		{"job not recorded", http.StatusServiceUnavailable, func(_ *testing.T, _ *envFix, record *flakyRecord) func() {
			record.fail.Store(true)
			return func() { record.fail.Store(false) }
		}},
		{"owner cap", http.StatusTooManyRequests, func(t *testing.T, f *envFix, _ *flakyRecord) func() {
			t.Helper()
			done := make(chan struct{})
			job, err := f.jobHub.Start(jobs.Spec{Kind: "pull", Owner: "user:id-operator-1"}, func(ctx context.Context, _ *jobs.Reporter) {
				select {
				case <-done:
				case <-ctx.Done():
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			return func() {
				close(done)
				if _, err := f.jobHub.Wait(testsupport.Context(t), job.ID); err != nil {
					t.Fatal(err)
				}
			}
		}},
		{"deploy row not written", http.StatusInternalServerError, func(t *testing.T, f *envFix, _ *flakyRecord) func() {
			t.Helper()
			exec := func(q string) {
				if _, err := f.st.Write.Exec(q); err != nil {
					t.Fatal(err)
				}
			}
			exec(`CREATE TRIGGER no_deploy_row BEFORE INSERT ON stack_deploys BEGIN SELECT RAISE(ABORT, 'no deploy row'); END`)
			return func() { exec(`DROP TRIGGER no_deploy_row`) }
		}},
	}
}

func refusalFix(t *testing.T) (*envFix, envBody, *flakyRecord, *roleCaller, stackAnswer) {
	t.Helper()
	record := &flakyRecord{}
	f, e := stackEnvTuned(t, func(f *envFix) {
		f.jobHub = jobs.New(jobs.Options{Store: record, MaxRunningPerUser: 1})
		t.Cleanup(f.jobHub.Close)
	})
	admin := f.caller(t, e, "envadmin-1", "admin")
	op := f.caller(t, e, "operator-1", "operator")
	st := newStack(t, admin, "refused")
	f.deployGood(t, op, st.ID, composeWeb127)
	f.deployGood(t, op, st.ID, composeWeb128)
	return f, e, record, op, st
}

// settleJobs waits for every job the hub holds, a refused start's cancelled one included.
func settleJobs(t *testing.T, f *envFix) {
	t.Helper()
	for _, j := range f.jobHub.List(func(jobs.Job) bool { return true }) {
		if _, err := f.jobHub.Wait(testsupport.Context(t), j.ID); err != nil {
			t.Fatal(err)
		}
		if got, _ := f.jobHub.Get(j.ID); got.State != "done" && got.Meta["recorded"] != "" {
			t.Errorf("job %s (%s) says it was recorded as revision %s, which is not kept", got.ID, got.State, got.Meta["recorded"])
		}
	}
}

func TestRefusedDeployLeavesTheStackAsItWas(t *testing.T) {
	t.Parallel()
	for _, r := range refusals() {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f, _, record, op, st := refusalFix(t)
			version := saveCompose(t, op, st.ID, composeWeb129, `[]`)
			before := readStackView(t, op, st.ID)
			body := `{"draftVersion":` + itoaT(version) + `}`

			disarm := r.arm(t, f, record)
			rec := op.deploy(st.ID, body)
			if rec.Code != r.status {
				t.Fatalf("refused deploy: %d %s, want %d", rec.Code, rec.Body, r.status)
			}
			disarm()
			settleJobs(t, f)
			if after := readStackView(t, op, st.ID); after != before {
				t.Errorf("after a refused deploy:\n got %+v\nwant %+v", after, before)
			}

			// The same deploy sent again is the next revision, and the draft starts from it.
			rec = op.deploy(st.ID, body)
			if rec.Code != http.StatusAccepted {
				t.Fatalf("deploy again: %d %s", rec.Code, rec.Body)
			}
			got := answerOf[struct {
				JobID    string `json:"jobId"`
				Revision int64  `json:"revision"`
			}](t, rec)
			if job := f.awaitDeploy(t, got.JobID); job.State != "done" || got.Revision != 3 {
				t.Fatalf("deploy again = %+v as revision %d, want done as 3", job, got.Revision)
			}
			if after := readStackView(t, op, st.ID); after.base != 3 {
				t.Errorf("the draft's base after an accepted deploy = %d, want 3", after.base)
			}
		})
	}
}

func TestRefusedRollbackRestoresTheSameVersionWhenSentAgain(t *testing.T) {
	t.Parallel()
	for _, r := range refusals() {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f, _, record, op, st := refusalFix(t)
			before := readStackView(t, op, st.ID)

			disarm := r.arm(t, f, record)
			rec := op.do(http.MethodPost, rollbackPath(st.ID), "")
			if rec.Code != r.status {
				t.Fatalf("refused roll back: %d %s, want %d", rec.Code, rec.Body, r.status)
			}
			disarm()
			settleJobs(t, f)
			if after := readStackView(t, op, st.ID); after != before {
				t.Errorf("after a refused roll back:\n got %+v\nwant %+v", after, before)
			}

			rec = op.do(http.MethodPost, rollbackPath(st.ID), "")
			if rec.Code != http.StatusAccepted {
				t.Fatalf("roll back again: %d %s", rec.Code, rec.Body)
			}
			if job := f.awaitDeploy(t, startedJobID(t, rec)); job.State != "done" {
				t.Fatalf("roll back again = %+v, want it done", job)
			}
			if origin, from := f.revisionOrigin(t, st.ID, 3); origin != "rollback" || from != 1 {
				t.Errorf("revision 3 = %s of #%d, want a roll back of #1", origin, from)
			}
		})
	}
}

// An automatic deploy that could not be started leaves no revision and is tried again at the next check.
func TestRefusedAutoDeployIsTriedAgain(t *testing.T) {
	t.Parallel()
	a := newAutoFix(t)
	operator := a.f.asRoleOn(t, "u-operator", a.env, "operator")
	a.turnOn(t, operator)
	if _, err := a.f.st.Write.Exec(`CREATE TRIGGER no_deploy_row BEFORE INSERT ON stack_deploys BEGIN SELECT RAISE(ABORT, 'no deploy row'); END`); err != nil {
		t.Fatal(err)
	}
	head := a.commitCompose(t, "services:\n  web:\n    image: nginx:1.28\n    env_file: web.env\n", "bump nginx")
	if out := a.checkNow(t, operator, a.stackID, a.ended); out != gitsync.OutcomeBehind {
		t.Fatalf("check = %s, want behind", out)
	}
	settleJobs(t, a.f)
	if n := a.f.count(t, `SELECT COUNT(*) FROM stack_snapshots WHERE kind = 'revision'`); n != 1 {
		t.Errorf("revisions after a refused automatic deploy = %d, want the 1 from before", n)
	}
	if got := a.readGit(t, a.admin, a.stackID); got.Status != "behind" {
		t.Errorf("git after a refused automatic deploy = %+v, want behind still", got)
	}

	if _, err := a.f.st.Write.Exec(`DROP TRIGGER no_deploy_row`); err != nil {
		t.Fatal(err)
	}
	a.poll(t)
	if job := a.f.awaitDeploy(t, a.lastJob(t)); job.State != "done" {
		t.Fatalf("the next round's deploy = %+v, want it done", job)
	}
	if trigger, commit := a.revisionTrigger(t, 2); trigger != "poll" || commit != head {
		t.Errorf("revision #2 = trigger %q commit %s, want a poll at %s", trigger, commit, head)
	}
}
