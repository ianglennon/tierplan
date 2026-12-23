// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package acme

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/ianglennon/tierplan/internal/acme/acmetest"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// A certificate run an admin asks for hands the request on to the job hub (plan 49-16, JOB-04, JOB-01, D-08, D-22), so it is
// on record or does not start. The scheduler's and the start-time issue's runs have no request behind them and start all
// the same.

// startRecord is a Persister that writes no start while refuse is set, and counts the starts it refused.
type startRecord struct {
	refuse  atomic.Bool
	refused atomic.Int64
}

func (p *startRecord) Started(context.Context, jobs.Job) error {
	if !p.refuse.Load() {
		return nil
	}
	p.refused.Add(1)
	return errors.New("the database is read-only")
}

func (p *startRecord) Ended(context.Context, jobs.Job) error { return nil }

// recordingHub is a hub on the environment's clock whose Persister the test controls.
func recordingHub(t *testing.T, e *mgrEnv) (*jobs.Hub, *startRecord) {
	t.Helper()
	p := &startRecord{}
	hub := jobs.New(jobs.Options{Now: e.clock.Now, Store: p})
	t.Cleanup(hub.Close)
	return hub, p
}

// recordingMgrEnv is newMgrEnv with a manager over such a hub.
func recordingMgrEnv(t *testing.T) (*mgrEnv, *startRecord) {
	t.Helper()
	e := newMgrEnv(t)
	hub, p := recordingHub(t, e)
	e.hub = hub
	e.mgr = e.manager(e.inst, false)
	return e, p
}

// adminStarts are the two runs a person or a token asks for. needsCert says that a certificate has to be in use first.
var adminStarts = []struct {
	name      string
	needsCert bool
	start     func(ctx context.Context, m *Manager) (RunStart, error)
}{
	{"issue", false, func(ctx context.Context, m *Manager) (RunStart, error) { return m.Issue(ctx, "user:1") }},
	{"renew now", true, func(ctx context.Context, m *Manager) (RunStart, error) { return m.RenewNow(ctx, "user:1") }},
}

func TestStartHandsTheRequestOn(t *testing.T) {
	t.Parallel()
	for _, tc := range adminStarts {
		for who, token := range map[string]string{"a token": "tok-1", "a session": ""} {
			t.Run(tc.name+" by "+who, func(t *testing.T) {
				t.Parallel()
				e := newMgrEnv(t)
				if tc.needsCert {
					e.issue()
				}
				q := &jobs.Request{TokenID: token}

				rs, err := tc.start(jobs.WithRequest(testsupport.Context(t), q), e.mgr)
				if err != nil {
					t.Fatalf("start: %v", err)
				}
				job := e.wait(rs)
				if job.TokenID != token {
					t.Errorf("the job's token = %q, want %q", job.TokenID, token)
				}
				if got := q.JobIDs(); !slices.Equal(got, []string{rs.JobID}) {
					t.Errorf("the request's jobs = %v, want %v", got, []string{rs.JobID})
				}
			})
		}
	}
}

func TestStartNotRecordedLeavesNothing(t *testing.T) {
	t.Parallel()
	// A requested run whose row cannot be written is refused: no job, no run held, no run on record, no order at the CA and
	// no run-started hook. The same request goes through once the row can be written (D-08).
	for _, tc := range adminStarts {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, p := recordingMgrEnv(t)
			if tc.needsCert {
				e.issue()
			}
			p.refuse.Store(true)
			jobsBefore := len(e.hub.List(func(jobs.Job) bool { return true }))
			runsBefore, ordersBefore := len(e.runs()), e.fake.Count(acmetest.EndpointNewOrder)
			q := &jobs.Request{}
			announced := false
			ctx := WithRunStarted(jobs.WithRequest(testsupport.Context(t), q), func(RunStart) { announced = true })

			rs, err := tc.start(ctx, e.mgr)
			if !errors.Is(err, jobs.ErrNotRecorded) || rs.JobID != "" {
				t.Fatalf("start = %q, %v; want jobs.ErrNotRecorded and no job", rs.JobID, err)
			}
			if !q.NotRecorded() {
				t.Error("the request does not say its start was not recorded")
			}
			if e.mgr.runActive() {
				t.Error("the manager still holds an active run")
			}
			if n := len(e.hub.List(func(jobs.Job) bool { return true })); n != jobsBefore {
				t.Errorf("the hub holds %d jobs, want %d", n, jobsBefore)
			}
			if n := len(e.runs()); n != runsBefore {
				t.Errorf("runs on record = %d, want %d", n, runsBefore)
			}
			if announced {
				t.Error("the run-started hook was called for a run that did not start")
			}
			if n := e.fake.Count(acmetest.EndpointNewOrder); n != ordersBefore {
				t.Errorf("the CA saw %d orders, want %d", n, ordersBefore)
			}

			p.refuse.Store(false)
			rs, err = tc.start(jobs.WithRequest(testsupport.Context(t), &jobs.Request{}), e.mgr)
			if err != nil {
				t.Fatalf("the same start once the row can be written: %v", err)
			}
			e.wait(rs)
		})
	}

	t.Run("a scheduled renewal", func(t *testing.T) {
		t.Parallel()
		ctx := testsupport.Context(t)
		s := newSchedEnv(t, acmetest.Options{})
		hub, p := recordingHub(t, s.mgrEnv)
		s.hub, s.mgr = hub, s.build(hub, s.inst, false)
		s.issueFirst()
		p.refuse.Store(true)

		s.mgr.round(ctx) // asks the CA when to renew
		s.clock.Advance(s.state().RenewAt.Sub(s.clock.Now()))
		s.mgr.round(ctx)
		wantSystemRun(t, s, p, TriggerSchedule)
	})

	t.Run("a resume", func(t *testing.T) {
		t.Parallel()
		ctx := testsupport.Context(t)
		s := newSchedEnv(t, acmetest.Options{})
		release := s.fake.HoldValidation()
		if _, err := s.mgr.Issue(ctx, "user:1"); err != nil {
			release()
			t.Fatalf("Issue: %v", err)
		}
		s.clock.AwaitTimer(t, PollInterval) // the run waiting on the CA
		s.hub.Close()                       // as a shutdown cuts it short, with the order left open
		s.awaitRun()
		s.clock.Advance(PollInterval) // the cut-short run's timer is gone, so the next one seen is the resume's

		hub, p := recordingHub(t, s.mgrEnv)
		p.refuse.Store(true)
		s.hub, s.mgr = hub, s.build(hub, s.inst, false)
		if err := s.mgr.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		s.mgr.round(ctx)
		s.clock.AwaitTimer(t, PollInterval) // the resumed run waiting on the CA, which now validates
		release()
		s.clock.Advance(PollInterval)
		wantSystemRun(t, s, p, TriggerResume)
	})

	t.Run("the start-time issue", func(t *testing.T) {
		t.Parallel()
		e := newCFEnv(t)
		hub, p := recordingHub(t, e.mgrEnv)
		p.refuse.Store(true)
		e.hub = hub
		mgr := e.manager(e.dnsEnvVars(e.cf.Token))

		mgr.round(testsupport.Context(t))
		if got := e.awaitEnd(); got != OutcomeSucceeded {
			t.Fatalf("the start-time run ended %q, want succeeded\nlog:\n%s", got, e.logs.String())
		}
		if n := p.refused.Load(); n != 1 {
			t.Errorf("refused starts = %d, want the run's one", n)
		}
	})
}

// wantSystemRun waits for the run a round started although its row could not be written, and checks it is the system's.
func wantSystemRun(t *testing.T, s *schedEnv, p *startRecord, trigger string) {
	t.Helper()
	if n := p.refused.Load(); n != 1 {
		t.Fatalf("refused starts = %d, want the run's one", n)
	}
	if got := s.awaitRun(); got != OutcomeSucceeded {
		t.Fatalf("the run ended %q, want succeeded: %+v", got, s.runs())
	}
	if runs := s.runs(); len(runs) == 0 || runs[0].Trigger != trigger {
		t.Errorf("runs = %+v, want the newest triggered by %s", runs, trigger)
	}
	for _, job := range s.hub.List(func(jobs.Job) bool { return true }) {
		if job.TokenID != "" {
			t.Errorf("job %s names a token %q, want none", job.ID, job.TokenID)
		}
	}
}
