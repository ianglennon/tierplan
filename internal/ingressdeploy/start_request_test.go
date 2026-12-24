// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package ingressdeploy_test

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/ianglennon/tierplan/internal/ingressdeploy"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The ingress, self route and virtual IP starts hand the request that asked to the job hub (plan 49-16, JOB-04, JOB-01,
// D-08, D-22), so a token's jobs are counted as its own and a requested one never runs without its row. The ensure loop
// has no request behind it and runs all the same.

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

// useRecordingHub gives r a hub of its own whose Persister the test controls, once the fixture has made what it needs.
func useRecordingHub(t *testing.T, r *rig) *startRecord {
	t.Helper()
	p := &startRecord{}
	hub := jobs.New(jobs.Options{Store: p})
	t.Cleanup(hub.Close)
	r.svc.SetJobs(hub)
	r.hub = hub
	return p
}

// ingressStart is a fixture ready for one start a person or a token asks for. start answers the job's ID.
type ingressStart struct {
	r     *rig
	start func(ctx context.Context) (string, error)
}

func enableStart(t *testing.T) ingressStart {
	t.Helper()
	r := newRig(t, rigOptions{})
	return ingressStart{r, func(ctx context.Context) (string, error) {
		return r.svc.Enable(ctx, testActor, testOwner, r.envID, ingressdeploy.EnableRequest{})
	}}
}

func disableStart(t *testing.T) ingressStart {
	t.Helper()
	f := newDisableFix(t, disableOpts{})
	return ingressStart{f.rig, func(ctx context.Context) (string, error) {
		return f.svc.Disable(ctx, testActor, testOwner, f.envID, seesAll)
	}}
}

func selfRouteOnStart(t *testing.T) ingressStart {
	t.Helper()
	r, _, _, _ := newSelfRouteRig(t, selfRigOptions{})
	selfWaitNone(r)
	return ingressStart{r, func(ctx context.Context) (string, error) {
		return r.svc.EnableSelfRoute(ctx, testActor, testOwner, r.envID, ingressdeploy.SelfRouteRequest{Hostname: srHost}, selfRequester)
	}}
}

func selfRouteOffStart(t *testing.T) ingressStart {
	t.Helper()
	r, _, _, dom := newSelfRouteRig(t, selfRigOptions{})
	r.claimSelfRoute(dom)
	selfWaitNone(r)
	return ingressStart{r, func(ctx context.Context) (string, error) {
		return r.svc.DisableSelfRoute(ctx, testActor, testOwner, r.envID, selfRequester)
	}}
}

func vipEnableStart(t *testing.T) ingressStart {
	t.Helper()
	v := newVIPEnableRig(t, nil, nil)
	return ingressStart{v.rig, func(ctx context.Context) (string, error) {
		return v.svc.EnableVIP(ctx, testActor, testOwner, v.envID, ingressdeploy.VIPRequest{Address: vipTestAddress})
	}}
}

func vipChangeStart(t *testing.T) ingressStart {
	t.Helper()
	f := newVIPDisableFix(t, vipDisableOpts{})
	f.enabled()
	return ingressStart{f.rig, func(ctx context.Context) (string, error) {
		return f.svc.ChangeVIP(ctx, testActor, testOwner, f.envID, ingressdeploy.VIPRequest{Address: "10.9.0.60/24"})
	}}
}

func vipDisableStart(t *testing.T) ingressStart {
	t.Helper()
	f := newVIPDisableFix(t, vipDisableOpts{})
	f.enabled()
	return ingressStart{f.rig, func(ctx context.Context) (string, error) {
		return f.svc.DisableVIP(ctx, testActor, testOwner, f.envID)
	}}
}

func TestStartHandsTheRequestOn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, kind string
		fixture    func(*testing.T) ingressStart
	}{
		{"enable", ingressdeploy.JobKindEnable, enableStart},
		{"disable", ingressdeploy.JobKindDisable, disableStart},
		{"self route on", ingressdeploy.JobKindSelfRouteEnable, selfRouteOnStart},
		{"self route off", ingressdeploy.JobKindSelfRouteDisable, selfRouteOffStart},
		{"virtual IP enable", ingressdeploy.JobKindVIPEnable, vipEnableStart},
		{"virtual IP change", ingressdeploy.JobKindVIPChange, vipChangeStart},
		{"virtual IP disable", ingressdeploy.JobKindVIPDisable, vipDisableStart},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := tc.fixture(t)
			useRecordingHub(t, s.r)
			q := &jobs.Request{TokenID: "tok-1"}

			id, err := s.start(jobs.WithRequest(testsupport.Context(t), q))
			if err != nil || id == "" {
				t.Fatalf("start = %q, %v; want a job", id, err)
			}
			job := s.r.wait(id)
			if job.Kind != tc.kind || job.TokenID != "tok-1" {
				t.Errorf("job of kind %q with token %q, want %q and tok-1", job.Kind, job.TokenID, tc.kind)
			}
			if got := q.JobIDs(); !slices.Equal(got, []string{id}) {
				t.Errorf("the request's jobs = %v, want %v", got, []string{id})
			}
		})
	}
}

// A requested start whose row cannot be written is refused, leaves no job, no lock, no write to the engine and no audit
// row, and goes through once the row can be written. The ensure loop's own job runs although its row cannot be.
func TestStartNotRecordedLeavesNothing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		fixture func(*testing.T) ingressStart
	}{
		{"enable", enableStart},
		{"disable", disableStart},
		{"self route off", selfRouteOffStart},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := tc.fixture(t)
			p := useRecordingHub(t, s.r)
			p.refuse.Store(true)
			writes, rows := len(s.r.fake.Writes()), auditRows(s.r)
			q := &jobs.Request{TokenID: "tok-1"}

			id, err := s.start(jobs.WithRequest(testsupport.Context(t), q))
			if !errors.Is(err, jobs.ErrNotRecorded) || id != "" {
				t.Fatalf("start = %q, %v; want jobs.ErrNotRecorded and no job", id, err)
			}
			if !q.NotRecorded() {
				t.Error("the request does not say its start was not recorded")
			}
			if left := s.r.hub.List(func(jobs.Job) bool { return true }); len(left) != 0 {
				t.Errorf("the hub holds %+v, want no job", left)
			}
			if held, ok := s.r.locks.Held(s.r.envID); ok {
				t.Errorf("the environment's lock is still held by %+v", held)
			}
			if got := s.r.fake.Writes()[writes:]; len(got) != 0 {
				t.Errorf("the refused start wrote %v to the engine", got)
			}
			if got := auditRows(s.r); got != rows {
				t.Errorf("audit rows went from %d to %d, want none added", rows, got)
			}

			p.refuse.Store(false)
			id, err = s.start(jobs.WithRequest(testsupport.Context(t), &jobs.Request{TokenID: "tok-1"}))
			if err != nil {
				t.Fatalf("the same start once the row can be written: %v", err)
			}
			s.r.wait(id)
		})
	}

	t.Run("the ensure loop", func(t *testing.T) {
		t.Parallel()
		r := enabledStandaloneRig(t, standaloneRigOptions{})
		p := useRecordingHub(t, r.rig)
		p.refuse.Store(true)
		h := r.held()
		h.Proxy, h.NetworkSubnet = nil, ""
		r.sys.setHost(h)

		r.round()
		if p.refused.Load() != 1 {
			t.Fatalf("refused starts = %d, want the ensure job's one", p.refused.Load())
		}
		if got := r.sys.deployCount(); got != 2 {
			t.Errorf("deploys = %d, want 2: the loop's redeploy runs although its row could not be written", got)
		}
		if js := r.ensureJobs(); len(js) != 1 || js[0].State != jobs.JobDone || js[0].TokenID != "" {
			t.Errorf("ensure jobs = %+v, want one done job of the system's", js)
		}
	})
}

// auditRows is the number of audit rows.
func auditRows(r *rig) int {
	r.t.Helper()
	var n int
	if err := r.st.Read.QueryRow(`SELECT COUNT(*) FROM audit_log`).Scan(&n); err != nil {
		r.t.Fatalf("count audit rows: %v", err)
	}
	return n
}
