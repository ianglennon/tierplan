// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// odFix is an OnDemand over a rig whose service is running, a jobs hub and an audit log.
type odFix struct {
	*rig
	jh  *jobs.Hub
	log *auditLog
	od  *OnDemand
}

func newODFix(t *testing.T, envs ...string) *odFix {
	t.Helper()
	r := newRig(t, envs...)
	for _, env := range envs {
		r.setPolicy(env, Overrides{Enabled: ptr(true)})
	}
	jh := jobs.New(jobs.Options{Coalesce: time.Nanosecond})
	t.Cleanup(jh.Close)
	f := &odFix{rig: r, jh: jh, log: &auditLog{}}
	f.od = &OnDemand{Service: r.svc, Store: r.store, Holders: r.holders, Policy: r.cache, Jobs: jh, Audit: f.log}
	r.start()
	return f
}

// name gives the holders of agent in env the names and stacks.
func (f *odFix) name(env, agent string, names, stacks []string) {
	f.t.Helper()
	hs := f.holdersOf(env)
	for i := range hs {
		if hs[i].AgentID == agent {
			hs[i].Names, hs[i].Stacks = names, stacks
		}
	}
	f.holders.set(env, hs...)
}

func (f *odFix) start(env string, scope ScanScope, force bool) (jobs.Job, error) {
	f.t.Helper()
	return f.od.Start(testsupport.Context(f.t), StartRequest{
		EnvID: env, Scope: scope, Force: force, Owner: "user:u1",
		Actor: audit.Actor{Type: audit.ActorUser, ID: "u1", Name: "Una"}, IP: "192.0.2.7", UserAgent: "test-agent",
	})
}

// finished starts a scan and waits for its job to end.
func (f *odFix) finished(env string, scope ScanScope, force bool) jobs.Job {
	f.t.Helper()
	job, err := f.start(env, scope, force)
	if err != nil {
		f.t.Fatalf("Start: %v", err)
	}
	return f.wait(job.ID)
}

func (f *odFix) wait(id string) jobs.Job {
	f.t.Helper()
	job, err := f.jh.Wait(testsupport.Context(f.t), id)
	if err != nil {
		f.t.Fatalf("Wait: %v", err)
	}
	return job
}

// awaitItem waits on the job's events until the item satisfies ok, and returns it.
func (f *odFix) awaitItem(id, itemID string, ok func(jobs.Item) bool) jobs.Item {
	f.t.Helper()
	ctx := testsupport.Context(f.t)
	snap, ch, cancel, err := f.jh.Subscribe(ctx, id, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	defer cancel()
	for _, it := range snap.Items {
		if it.ID == itemID && ok(it) {
			return it
		}
	}
	for {
		select {
		case ev, open := <-ch:
			if !open {
				f.t.Fatalf("the job ended before item %s reached the wanted state", itemID)
			}
			if ev.Item != nil && ev.Item.ID == itemID && ok(*ev.Item) {
				return *ev.Item
			}
		case <-ctx.Done():
			f.t.Fatalf("item %s did not reach the wanted state: %v", itemID, ctx.Err())
		}
	}
}

func TestOnDemandImage(t *testing.T) {
	f := newODFix(t, "env-a")
	k := storeKey(1)
	f.addClassic("env-a", "agent-a", k)

	job, err := f.start("env-a", ScanScope{Image: k.Digest}, false)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if job.Kind != "vuln_scan" || job.EnvID != "env-a" || job.Owner != "user:u1" || len(job.Items) != 1 {
		t.Fatalf("job = %+v, want one item of kind vuln_scan for env-a owned by user:u1", job)
	}
	job = f.wait(job.ID)
	if job.State != jobs.JobDone {
		t.Fatalf("job state = %s, want done: %+v", job.State, job.Items)
	}
	it := job.Items[0]
	if it.State != jobs.ItemDone {
		t.Fatalf("item = %+v, want done", it)
	}
	want := map[string]string{"critical": "0", "high": "1", "medium": "0", "low": "0", "unknown": "0"}
	for k, v := range want {
		if it.Result[k] != v {
			t.Errorf("result[%s] = %q, want %q (result %v)", k, it.Result[k], v, it.Result)
		}
	}
	if _, ok := it.Result["keys"]; ok {
		t.Errorf("result has keys for a single key: %v", it.Result)
	}
	res, ok, err := f.store.ReadResult(testsupport.Context(t), k, "env-a")
	if err != nil || !ok || res.Counts.High != 1 {
		t.Errorf("stored result = %+v, %v, %v; want the scan's counts", res.Counts, ok, err)
	}

	rows := f.log.list()
	if len(rows) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(rows))
	}
	row := rows[0]
	if row.Action != audit.ActionVulnScanStarted || row.Actor.ID != "u1" || row.EnvID != "env-a" || row.Result != audit.ResultSuccess ||
		row.IP != "192.0.2.7" || row.UserAgent != "test-agent" {
		t.Errorf("audit row = %+v", row)
	}
	d := row.Details
	if d["job"] != job.ID || d["items"] != "1" || d["scope"] != "image" || d["image"] != k.Digest || d["force"] != "false" {
		t.Errorf("audit details = %v", d)
	}
}
