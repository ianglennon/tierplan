// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/proto/scanwire"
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

// labels are the labels of a job's items, in order.
func labels(job jobs.Job) []string {
	var out []string
	for _, it := range job.Items {
		out = append(out, it.Label)
	}
	return out
}

func TestOnDemandItemsPerKey(t *testing.T) {
	f := newODFix(t, "env-a")
	amd := func(n int) Key { return storeKey(n) }
	arm := func(n int) Key { k := storeKey(n); k.Platform = "linux/arm64"; return k }

	// The same image on three nodes and a standalone host is one item; a multi-arch image held as amd64 and arm64
	// is two. They are added out of order, so the order of the job is the sort's, not the arrival's.
	for _, a := range []string{"node-1", "node-2", "node-3", "standalone"} {
		f.addClassic("env-a", a, amd(1))
		f.name("env-a", a, []string{"zeta:1"}, nil)
	}
	f.addClassic("env-a", "multi-arm", arm(2))
	f.name("env-a", "multi-arm", []string{"multi:1"}, nil)
	f.addClassic("env-a", "multi-amd", amd(3))
	f.name("env-a", "multi-amd", []string{"multi:1"}, nil)
	f.addClassic("env-a", "first", amd(4))
	f.name("env-a", "first", []string{"alpha:1"}, nil)

	job := f.finished("env-a", ScanScope{All: true}, false)
	want := []string{"alpha:1 (linux/amd64)", "multi:1 (linux/amd64)", "multi:1 (linux/arm64)", "zeta:1 (linux/amd64)"}
	if got := labels(job); !slices.Equal(got, want) {
		t.Fatalf("items = %v, want %v", got, want)
	}
	if job.State != jobs.JobDone {
		t.Errorf("job = %s, want done: %+v", job.State, job.Items)
	}
	if n := len(f.hub.requests()); n != 4 {
		t.Errorf("%d scans, want one for each distinct key", n)
	}
	rows := f.log.list()
	if len(rows) != 1 || rows[0].Details["items"] != "4" || rows[0].Details["scope"] != "environment" {
		t.Errorf("audit = %+v, want one row for 4 items of the whole environment", rows)
	}
}

func TestOnDemandStack(t *testing.T) {
	f := newODFix(t, "env-a")
	f.addClassic("env-a", "agent-a", storeKey(1))
	f.name("env-a", "agent-a", []string{"shop-web:1"}, []string{"shop"})
	f.addClassic("env-a", "agent-b", storeKey(2))
	f.name("env-a", "agent-b", []string{"blog-web:1"}, []string{"blog"})
	f.addClassic("env-a", "agent-c", storeKey(3))
	f.name("env-a", "agent-c", []string{"loose:1"}, nil)

	job := f.finished("env-a", ScanScope{Stack: "shop"}, false)
	if got := labels(job); !slices.Equal(got, []string{"shop-web:1 (linux/amd64)"}) {
		t.Fatalf("items = %v, want only the shop stack's image", got)
	}
	calls := f.hub.requests()
	if len(calls) != 1 || calls[0].Call.Request.Image != storeKey(1).Digest {
		t.Errorf("scans = %+v, want one of the shop image", calls)
	}
	if got := f.log.list()[0].Details["stack"]; got != "shop" {
		t.Errorf("audit stack = %q", got)
	}

	if _, err := f.start("env-a", ScanScope{Stack: "nothing"}, false); !errors.Is(err, ErrNothingToScan) {
		t.Errorf("a stack that holds nothing: %v, want ErrNothingToScan", err)
	}
}

func TestOnDemandReference(t *testing.T) {
	f := newODFix(t, "env-a")
	digest := "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	f.addClassic("env-a", "agent-a", storeKey(1))
	f.name("env-a", "agent-a", []string{"docker.io/library/nginx:1.27", "docker.io/library/nginx@" + digest}, nil)
	f.addClassic("env-a", "agent-b", storeKey(2))
	f.name("env-a", "agent-b", []string{"ghcr.io/acme/web:2"}, nil)

	for _, ref := range []string{"nginx:1.27", "docker.io/library/nginx:1.27", "library/nginx:1.27", "nginx@" + digest, "nginx:1.27@" + digest} {
		job := f.finished("env-a", ScanScope{Image: ref}, false)
		if got := labels(job); !slices.Equal(got, []string{"docker.io/library/nginx:1.27 (linux/amd64)"}) {
			t.Errorf("%q: items = %v, want the nginx image", ref, got)
		}
	}
	if job := f.finished("env-a", ScanScope{Image: "ghcr.io/acme/web:2", Platform: "linux/amd64"}, false); len(job.Items) != 1 {
		t.Errorf("a name with its platform: %d items, want 1", len(job.Items))
	}
	for _, scope := range []ScanScope{
		{Image: "nginx:1.26"},
		{Image: "nginx"},
		{Image: "ghcr.io/acme/web:2", Platform: "linux/arm64"},
		{Image: storeKey(9).Digest},
	} {
		if _, err := f.start("env-a", scope, false); !errors.Is(err, ErrNothingToScan) {
			t.Errorf("%+v: %v, want ErrNothingToScan", scope, err)
		}
	}
	// By image ID.
	if job := f.finished("env-a", ScanScope{Image: storeKey(2).Digest}, false); !slices.Equal(labels(job), []string{"ghcr.io/acme/web:2 (linux/amd64)"}) {
		t.Errorf("by ID: items = %v", labels(job))
	}
}

func TestOnDemandUpToDate(t *testing.T) {
	f := newODFix(t, "env-a")
	k := storeKey(1)
	f.addClassic("env-a", "agent-a", k)

	first := f.finished("env-a", ScanScope{Image: k.Digest}, false)
	if first.State != jobs.JobDone || first.Items[0].Code != "" {
		t.Fatalf("first scan = %s %+v, want a done scan", first.State, first.Items)
	}
	second := f.finished("env-a", ScanScope{Image: k.Digest}, false)
	it := second.Items[0]
	if second.State != jobs.JobDone || it.State != jobs.ItemDone || it.Code != "up_to_date" || it.Result["high"] != "1" {
		t.Fatalf("second scan = %s %+v, want done as up_to_date with the stored counts", second.State, it)
	}
	if n := len(f.hub.requests()); n != 1 {
		t.Errorf("%d requests, want the current result to need none", n)
	}

	// Force scans in full whatever is stored (D-03a).
	forced := f.finished("env-a", ScanScope{Image: k.Digest}, true)
	if forced.Items[0].Code != "" || forced.Items[0].State != jobs.ItemDone || len(f.hub.requests()) != 2 {
		t.Errorf("forced = %+v with %d requests, want a full scan", forced.Items[0], len(f.hub.requests()))
	}
	if forced.Meta["force"] != "true" || f.log.list()[2].Details["force"] != "true" {
		t.Errorf("force is not carried in the meta (%v) and the audit row", forced.Meta)
	}

	// A new scanner version asks for a full scan of the key.
	f.hub.mu.Lock()
	v := f.hub.views["agent-a"]
	v.Facts.ScannerVersion = "0.78.0"
	f.hub.views["agent-a"] = v
	f.hub.mu.Unlock()
	f.finished("env-a", ScanScope{Image: k.Digest}, false)
	if n := len(f.hub.requests()); n != 3 {
		t.Errorf("%d requests, want a new scanner version to scan again", n)
	}
}

func TestOnDemandRematch(t *testing.T) {
	f := newODFix(t, "env-a")
	k := storeKey(1)
	f.addClassic("env-a", "agent-a", k)
	in := saveInput(k, ScopeShared, storeT0.Add(-30*time.Hour), testFinding("CVE-OLD"))
	in.Source.EnvID = "env-a"
	in.DBBuiltAt = ingestDBBuilt.Add(-6 * time.Hour)
	in.Inventory = []byte("inventory-of-" + k.Digest)
	if err := f.store.Save(testsupport.Context(t), in); err != nil {
		t.Fatal(err)
	}

	job := f.finished("env-a", ScanScope{Image: k.Digest}, false)
	if job.State != jobs.JobDone || job.Items[0].State != jobs.ItemDone {
		t.Fatalf("job = %s %+v", job.State, job.Items)
	}
	calls := f.hub.requests()
	if len(calls) != 1 || calls[0].Call.Request.Mode != scanwire.ModeRematch || string(calls[0].Call.Inventory) != "inventory-of-"+k.Digest {
		t.Fatalf("requests = %+v, want one re-match carrying the stored inventory", calls)
	}

	// With force the same stored result is scanned in full.
	in.DBBuiltAt = ingestDBBuilt.Add(-6 * time.Hour)
	if err := f.store.Save(testsupport.Context(t), in); err != nil {
		t.Fatal(err)
	}
	f.finished("env-a", ScanScope{Image: k.Digest}, true)
	calls = f.hub.requests()
	if len(calls) != 2 || calls[1].Call.Request.Mode == scanwire.ModeRematch || calls[1].Call.Request.Image != k.Digest {
		t.Fatalf("requests = %+v, want a full scan of the image second", calls)
	}

	// An older DB and no inventory is a full scan.
	k2 := storeKey(2)
	f.addClassic("env-a", "agent-b", k2)
	in2 := saveInput(k2, ScopeShared, storeT0.Add(-30*time.Hour), testFinding("CVE-OLD"))
	in2.DBBuiltAt = ingestDBBuilt.Add(-6 * time.Hour)
	if err := f.store.Save(testsupport.Context(t), in2); err != nil {
		t.Fatal(err)
	}
	f.finished("env-a", ScanScope{Image: k2.Digest}, false)
	calls = f.hub.requests()
	if len(calls) != 3 || calls[2].Call.Request.Mode == scanwire.ModeRematch {
		t.Fatalf("requests = %+v, want a full scan when there is no inventory", calls)
	}

	// An agent that predates the re-match does a full scan too.
	k3 := storeKey(3)
	f.addClassic("env-a", "agent-c", k3)
	f.hub.mu.Lock()
	v := f.hub.views["agent-c"]
	v.Facts.V = 1
	f.hub.views["agent-c"] = v
	f.hub.mu.Unlock()
	in3 := saveInput(k3, ScopeShared, storeT0.Add(-30*time.Hour), testFinding("CVE-OLD"))
	in3.DBBuiltAt = ingestDBBuilt.Add(-6 * time.Hour)
	in3.Inventory = []byte("inventory")
	if err := f.store.Save(testsupport.Context(t), in3); err != nil {
		t.Fatal(err)
	}
	f.finished("env-a", ScanScope{Image: k3.Digest}, false)
	calls = f.hub.requests()
	if len(calls) != 4 || calls[3].Call.Request.Mode == scanwire.ModeRematch {
		t.Fatalf("requests = %+v, want a full scan for an agent that cannot re-match", calls)
	}
}

// TestOnDemandSubSecondMirror: the mirror keeps the nanoseconds of the DB manifest, while a report and an agent's
// hello carry whole seconds. The same build must read as the same build, or every result looks behind the mirror
// and a re-match waits forever for a DB push the agent, which already holds that DB, never takes (found in the
// Phase 32 dry run against real Trivy).
func TestOnDemandSubSecondMirror(t *testing.T) {
	f := newODFix(t, "env-a")
	f.svc.Mirror = func(int) (time.Time, bool) { return ingestDBBuilt.Add(731363656 * time.Nanosecond), true }

	// A result scanned on the mirror's build is up to date.
	k := storeKey(1)
	f.addClassic("env-a", "agent-a", k)
	f.setDB("agent-a", ingestDBBuilt)
	f.finished("env-a", ScanScope{Image: k.Digest}, false)
	again := f.finished("env-a", ScanScope{Image: k.Digest}, false)
	if it := again.Items[0]; it.Code != "up_to_date" || len(f.hub.requests()) != 1 {
		t.Fatalf("second scan = %+v with %d requests, want up_to_date and no request", it, len(f.hub.requests()))
	}

	// A result on an older DB is re-matched at once by an agent that holds the mirror's build.
	k2 := storeKey(2)
	f.addClassic("env-a", "agent-b", k2)
	f.setDB("agent-b", ingestDBBuilt)
	in := saveInput(k2, ScopeShared, storeT0.Add(-30*time.Hour), testFinding("CVE-OLD"))
	in.Source.EnvID = "env-a"
	in.DBBuiltAt = ingestDBBuilt.Add(-6 * time.Hour)
	in.Inventory = []byte("inventory")
	if err := f.store.Save(testsupport.Context(t), in); err != nil {
		t.Fatal(err)
	}
	job := f.finished("env-a", ScanScope{Image: k2.Digest}, false)
	calls := f.hub.requests()
	if job.Items[0].State != jobs.ItemDone || len(calls) != 2 || calls[1].Call.Request.Mode != scanwire.ModeRematch {
		t.Fatalf("job = %+v, requests = %+v, want one re-match", job.Items[0], calls)
	}
	if offers := f.hub.offered(); len(offers) != 0 {
		t.Errorf("DB offers = %v, want none: the agent holds the mirror's build", offers)
	}
	res, ok, err := f.store.ReadResult(testsupport.Context(t), k2, "env-a")
	if err != nil || !ok || !res.DBBuiltAt.Equal(ingestDBBuilt) {
		t.Errorf("result after the re-match = %+v, %v, %v, want it on the build %v", res.DBBuiltAt, ok, err, ingestDBBuilt)
	}
}

func TestOnDemandRefusals(t *testing.T) {
	f := newODFix(t, "env-a", "env-off", "env-empty")
	f.setPolicy("env-off", Overrides{Enabled: ptr(false)})
	f.addClassic("env-off", "agent-off", storeKey(1))
	f.addClassic("env-a", "agent-a", storeKey(2))

	if _, err := f.start("env-off", ScanScope{All: true}, false); !errors.Is(err, ErrScanningOff) {
		t.Errorf("scanning off: %v, want ErrScanningOff", err)
	}
	// An environment with no images starts no job (empty edge).
	if _, err := f.start("env-empty", ScanScope{All: true}, false); !errors.Is(err, ErrNothingToScan) {
		t.Errorf("an empty environment: %v, want ErrNothingToScan", err)
	}
	if _, err := f.start("env-a", ScanScope{Image: "other:1"}, false); !errors.Is(err, ErrNothingToScan) {
		t.Errorf("a scope that matches nothing: %v, want ErrNothingToScan", err)
	}
	if got := f.jh.List(func(jobs.Job) bool { return true }); len(got) != 0 {
		t.Errorf("%d jobs after the refusals, want none", len(got))
	}
	if got := f.log.list(); len(got) != 0 {
		t.Errorf("%d audit rows after the refusals, want none", len(got))
	}
	for _, scope := range []ScanScope{{}, {Image: "a:1", Stack: "s"}, {All: true, Stack: "s"}, {Platform: "linux/amd64", All: true}, {Image: "Not A Ref"}} {
		if _, err := f.start("env-a", scope, false); !errors.Is(err, ErrBadScope) {
			t.Errorf("%+v: %v, want ErrBadScope", scope, err)
		}
	}
}

func TestOnDemandTooMany(t *testing.T) {
	f := newODFix(t, "env-a")
	f.od.Jobs = jobs.New(jobs.Options{MaxRunningPerUser: 1})
	t.Cleanup(f.od.Jobs.Close)
	f.addClassic("env-a", "agent-a", storeKey(1))
	release := f.hub.holdAgent("agent-a")
	first, err := f.start("env-a", ScanScope{All: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	testsupport.Await(t, "the scan to start", f.hub.started)
	if _, err := f.start("env-a", ScanScope{All: true}, false); !errors.Is(err, jobs.ErrTooMany) {
		t.Errorf("a second job of the owner: %v, want jobs.ErrTooMany", err)
	}
	if n := len(f.log.list()); n != 1 {
		t.Errorf("%d audit rows, want only the job that started", n)
	}
	close(release)
	if job, err := f.od.Jobs.Wait(testsupport.Context(t), first.ID); err != nil || job.State != jobs.JobDone {
		t.Errorf("first job = %v, %v", job.State, err)
	}
}

func TestOnDemandUnauditedStartScansNothing(t *testing.T) {
	f := newODFix(t, "env-a")
	f.od.Audit = &fakeAudit{err: errBoom}
	f.addClassic("env-a", "agent-a", storeKey(1))
	if _, err := f.start("env-a", ScanScope{All: true}, false); !errors.Is(err, errBoom) {
		t.Fatalf("Start = %v, want the audit error", err)
	}
	jobList := f.jh.List(func(jobs.Job) bool { return true })
	if len(jobList) != 1 {
		t.Fatalf("%d jobs, want the one that was started and cancelled", len(jobList))
	}
	if job := f.wait(jobList[0].ID); job.State != jobs.JobCancelled {
		t.Errorf("job = %s, want cancelled", job.State)
	}
	if n := len(f.hub.requests()); n != 0 {
		t.Errorf("%d scans of an unaudited start, want none", n)
	}
	if n := len(f.svc.Live("env-a")); n != 0 {
		t.Errorf("%d items queued by an unaudited start", n)
	}
}

func TestOnDemandHintTwoKeys(t *testing.T) {
	f := newODFix(t, "env-a")
	kA, kB := storeKey(10), storeKey(11)
	const inspectA = "sha256:00000000000000000000000000000000000000000000000000000000000000a1"
	const inspectB = "sha256:00000000000000000000000000000000000000000000000000000000000000b2"
	hA := f.addHint("env-a", "agent-a", inspectA, "same-layers", kA)
	hB := f.addHint("env-a", "agent-b", inspectB, "same-layers", kB)
	if hA.Hint != hB.Hint {
		t.Fatal("the two holders must share a hint")
	}
	f.name("env-a", "agent-a", []string{"app:1"}, nil)
	f.name("env-a", "agent-b", []string{"app:1-arm"}, nil)

	job := f.finished("env-a", ScanScope{All: true}, false)
	if len(job.Items) != 1 || job.State != jobs.JobDone {
		t.Fatalf("job = %s with %d items, want one item done", job.State, len(job.Items))
	}
	it := job.Items[0]
	if it.State != jobs.ItemDone || it.Result["keys"] != "2" || it.Result["high"] != "2" {
		t.Errorf("item = %+v, want done with 2 keys and the summed counts", it)
	}
	if n := len(f.hub.requests()); n != 2 {
		t.Errorf("%d requests, want one export for each inspect ID", n)
	}
	// Each key's own result reads back.
	for _, k := range []Key{kA, kB} {
		if res, ok, err := f.store.ReadResult(testsupport.Context(t), k, "env-a"); err != nil || !ok || res.Counts.High != 1 {
			t.Errorf("result of %v = %+v, %v, %v", k, res.Counts, ok, err)
		}
	}
}

func TestOnDemandProgress(t *testing.T) {
	f := newODFix(t, "env-a")
	k := storeKey(1)
	f.addClassic("env-a", "agent-a", k)
	next := make(chan struct{})
	f.hub.script("agent-a", func(ctx context.Context, call tunnel.ScanCall) (tunnel.ScanOutcome, error) {
		step := func(p scanwire.ScanProgress) {
			call.Progress(p)
			select {
			case <-next:
			case <-ctx.Done():
			}
		}
		step(scanwire.ScanProgress{State: scanwire.StateExporting, Bytes: 4096})
		step(scanwire.ScanProgress{State: scanwire.StateScanning})
		step(scanwire.ScanProgress{State: scanwire.StateQueued, QueuePosition: -3})
		step(scanwire.ScanProgress{State: "some other words of the agent", Bytes: -5})
		return okOutcome(k), nil
	})
	job, err := f.start("env-a", ScanScope{Image: k.Digest}, false)
	if err != nil {
		t.Fatal(err)
	}

	it := f.awaitItem(job.ID, "1", func(it jobs.Item) bool { return it.Detail == "exporting" })
	if it.State != jobs.ItemRunning || it.Current != 4096 || it.Unit != "bytes" {
		t.Errorf("exporting item = %+v, want running with 4096 bytes", it)
	}
	next <- struct{}{}
	it = f.awaitItem(job.ID, "1", func(it jobs.Item) bool { return it.Detail == "scanning" })
	if it.State != jobs.ItemRunning || it.Current != 4096 {
		t.Errorf("scanning item = %+v, want running, with the bytes kept", it)
	}
	next <- struct{}{}
	it = f.awaitItem(job.ID, "1", func(it jobs.Item) bool { return it.Detail == "queued" })
	if it.Result["queue_position"] != "0" {
		t.Errorf("queued item result = %v, want a position of -3 shown as 0", it.Result)
	}
	next <- struct{}{}
	next <- struct{}{}
	job = f.wait(job.ID)
	it = job.Items[0]
	if it.State != jobs.ItemDone || it.Detail == "some other words of the agent" || it.Current < 0 {
		t.Errorf("finished item = %+v, want done and none of the agent's own words", it)
	}
}

func TestOnDemandCancel(t *testing.T) {
	f := newODFix(t, "env-a")
	f.svc.SetCaps(Caps{Env: 1, Global: 4, RematchGlobal: 2})
	kA, kB := storeKey(1), storeKey(2)
	f.addClassic("env-a", "agent-a", kA)
	f.name("env-a", "agent-a", []string{"a:1"}, nil)
	f.addClassic("env-a", "agent-b", kB)
	f.name("env-a", "agent-b", []string{"b:1"}, nil)
	release := f.hub.holdAgent("agent-a")

	job, err := f.start("env-a", ScanScope{All: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	if c := testsupport.Await(t, "the first scan to start", f.hub.started); c.Agent != "agent-a" {
		t.Fatalf("the first scan ran on %s, want agent-a", c.Agent)
	}
	if err := f.jh.Cancel(job.ID); err != nil {
		t.Fatal(err)
	}
	// The waiting item is cancelled and its waiter is off the queue; the running one is not touched.
	it := f.awaitItem(job.ID, "2", func(it jobs.Item) bool { return it.State == jobs.ItemCancelled })
	if it.Code != jobs.CodeCancelled {
		t.Errorf("cancelled item = %+v", it)
	}
	live := f.svc.Live("env-a")
	if len(live) != 1 || live[0].State != ViewScanning || live[0].Target.Key == nil || *live[0].Target.Key != kA {
		t.Fatalf("queue after the cancel = %+v, want only the running scan of %v", live, kA)
	}

	close(release)
	job = f.wait(job.ID)
	if got := job.Items[0]; got.State != jobs.ItemDone || got.Result["high"] != "1" {
		t.Errorf("running item = %+v, want it to finish done after the cancel", got)
	}
	if job.State != jobs.JobPartial {
		t.Errorf("job = %s, want partial: one item done, one cancelled", job.State)
	}
	if res, ok, err := f.store.ReadResult(testsupport.Context(t), kA, "env-a"); err != nil || !ok || res.Status != StatusScanned {
		t.Errorf("result of the running scan = %+v, %v, %v; want it stored", res, ok, err)
	}
	if _, ok, _ := f.store.ReadResult(testsupport.Context(t), kB, "env-a"); ok {
		t.Error("the cancelled item was scanned")
	}
	if n := len(f.hub.requests()); n != 1 {
		t.Errorf("%d scans, want only the running one", n)
	}
}

// items resolves what env holds into job items and the specs of a job that has them, as Start does.
func (f *odFix) items(env string) ([]*odItem, []jobs.ItemSpec) {
	f.t.Helper()
	groups, err := f.od.resolve(testsupport.Context(f.t), env, func(Holder) bool { return true })
	if err != nil {
		f.t.Fatal(err)
	}
	items := make([]*odItem, len(groups))
	specs := make([]jobs.ItemSpec, len(groups))
	for i, g := range groups {
		items[i] = newODItem(strconv.Itoa(i+1), g)
		specs[i] = jobs.ItemSpec{ID: items[i].id, Label: g.name, Kind: "image"}
	}
	return items, specs
}

// cancelWaiting takes the waiter off an item that waits, and only off that one: not off a running item, whose scan
// finishes (D-20), and not off one that ended, whose outcome is on its way. The look at the item and the removal are
// one step in the queue; the old look at Live and then Remove reported an item that had ended as cancelled.
func TestOnDemandCancelWaiting(t *testing.T) {
	f := newODFix(t, "env-a")
	f.svc.SetCaps(Caps{Env: 1, Global: 4, RematchGlobal: 2})
	kA, kB := storeKey(1), storeKey(2)
	f.addClassic("env-a", "agent-a", kA)
	f.name("env-a", "agent-a", []string{"a:1"}, nil)
	f.addClassic("env-a", "agent-b", kB)
	f.name("env-a", "agent-b", []string{"b:1"}, nil)
	release := f.hub.holdAgent("agent-a")

	items, _ := f.items("env-a")
	if len(items) != 2 {
		t.Fatalf("%d items, want 2", len(items))
	}
	a, b := items[0], items[1]
	for _, it := range items {
		it.env, it.scope = "env-a", ScopeShared
		f.od.submit(it, f.od.scanRequest(it))
	}
	if c := testsupport.Await(t, "the first scan to start", f.hub.started); c.Agent != "agent-a" {
		t.Fatalf("the first scan ran on %s, want agent-a", c.Agent)
	}

	if f.od.cancelWaiting(a) {
		t.Error("cancelWaiting took the waiter off a running item")
	}
	if !f.od.cancelWaiting(b) {
		t.Error("cancelWaiting did not take the waiter off the waiting item")
	}
	if f.od.cancelWaiting(b) {
		t.Error("cancelWaiting took a waiter off twice")
	}
	if f.svc.queue.Has(b.qid) {
		t.Error("the waiting item is still queued with nobody waiting for it")
	}
	live := f.svc.Live("env-a")
	if len(live) != 1 || live[0].State != ViewScanning || live[0].Target.Key == nil || *live[0].Target.Key != kA {
		t.Fatalf("queue after the cancel = %+v, want only the running scan of %v", live, kA)
	}

	close(release)
	if o := testsupport.Await(t, "the running scan's outcome", a.outcome); o.State != StateScanned {
		t.Errorf("outcome of the running scan = %+v, want it scanned: its waiter was left alone", o)
	}
	if f.od.cancelWaiting(a) {
		t.Error("cancelWaiting returned true for an item whose scan ended and was reported")
	}
	if n := len(f.hub.requests()); n != 1 {
		t.Errorf("%d scans, want only the running one", n)
	}
}

// A cancel that reaches a driver after its scan ended, so that the job's cancel and the scan's outcome are both ready,
// still ends the item done: a scan that ran is stored, and the item says so whichever the driver looks at first.
func TestOnDemandDriveEndedItemWinsOverCancel(t *testing.T) {
	f := newODFix(t, "env-a")
	const n = 16
	items := make([]*odItem, n)
	specs := make([]jobs.ItemSpec, n)
	for i := range items {
		id := strconv.Itoa(i + 1)
		items[i] = newODItem(id, nil)
		items[i].env = "env-a"
		specs[i] = jobs.ItemSpec{ID: id, Label: "image " + id, Kind: "image"}
	}
	job, err := f.jh.Start(jobs.Spec{Kind: JobKind, EnvID: "env-a", Owner: "user:u1", Items: specs}, func(ctx context.Context, r *jobs.Reporter) {
		if err := f.jh.Cancel(r.JobID()); err != nil {
			t.Errorf("Cancel: %v", err)
		}
		var wg sync.WaitGroup
		for _, it := range items {
			// The scan ended before the driver looked: nothing is queued, and the outcome is on the channel.
			it.outcome <- Outcome{State: StateScanned}
			wg.Add(1)
			go func() {
				defer wg.Done()
				f.od.drive(ctx, r, it)
			}()
		}
		wg.Wait()
	})
	if err != nil {
		t.Fatal(err)
	}
	got := f.wait(job.ID)
	for _, it := range got.Items {
		if it.State != jobs.ItemDone {
			t.Errorf("item %s = %s (%s), want done: its scan ended before the cancel was seen", it.ID, it.State, it.Code)
		}
	}
	if got.State != jobs.JobDone {
		t.Errorf("job = %s, want done", got.State)
	}
}

// A job cancelled before every item was queued ends the items it did not queue at once. It must not leave them
// waiting until the scans that are already running have finished, which may be minutes.
func TestOnDemandRunEndsItemsItDidNotQueue(t *testing.T) {
	f := newODFix(t, "env-a")
	f.addClassic("env-a", "agent-a", storeKey(1))
	f.name("env-a", "agent-a", []string{"a:1"}, nil)
	f.addClassic("env-a", "agent-b", storeKey(2))
	f.name("env-a", "agent-b", []string{"b:1"}, nil)
	items, specs := f.items("env-a")

	// The job can end inside run, once its items have, so what run left is handed over on a channel.
	returned := make(chan []jobs.Item, 1)
	job, err := f.jh.Start(jobs.Spec{Kind: JobKind, EnvID: "env-a", Owner: "user:u1", Items: specs}, func(ctx context.Context, r *jobs.Reporter) {
		if err := f.jh.Cancel(r.JobID()); err != nil {
			t.Errorf("Cancel: %v", err)
		}
		f.od.run(ctx, r, StartRequest{EnvID: "env-a"}, ScopeShared, items)
		// Read before the hub settles the job: what run itself left unfinished would still be waiting.
		j, _ := f.jh.Get(r.JobID())
		returned <- j.Items
	})
	if err != nil {
		t.Fatal(err)
	}
	atReturn := testsupport.Await(t, "run to return", returned)
	got := f.wait(job.ID)
	if len(atReturn) != 2 {
		t.Fatalf("items when run returned = %+v, want both", atReturn)
	}
	for _, it := range atReturn {
		if it.State != jobs.ItemCancelled || it.Code != jobs.CodeCancelled {
			t.Errorf("item %s when run returned = %s (%s), want cancelled", it.ID, it.State, it.Code)
		}
	}
	if got.State != jobs.JobCancelled {
		t.Errorf("job = %s, want cancelled", got.State)
	}
	if n := len(f.hub.requests()); n != 0 {
		t.Errorf("%d scans, want none: the job was cancelled before anything was queued", n)
	}
}

func TestOnDemandHubClosing(t *testing.T) {
	f := newODFix(t, "env-a")
	k := storeKey(1)
	f.addClassic("env-a", "agent-a", k)
	release := f.hub.holdAgent("agent-a")
	job, err := f.start("env-a", ScanScope{All: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	testsupport.Await(t, "the scan to start", f.hub.started)
	f.jh.Close()
	got, ok := f.jh.Get(job.ID)
	if !ok || got.State != jobs.JobInterrupted || got.Items[0].State != jobs.ItemFailed || got.Items[0].Code != jobs.CodeInterrupted {
		t.Errorf("job after the hub closed = %+v, want it and its item interrupted", got)
	}
	close(release)
}

func TestOnDemandImageGone(t *testing.T) {
	t.Run("no other holder", func(t *testing.T) {
		f := newODFix(t, "env-a")
		k := storeKey(1)
		f.addClassic("env-a", "agent-a", k)
		f.hub.script("agent-a", answer(errOutcome(scanwire.ErrImageGone), nil))
		job := f.finished("env-a", ScanScope{All: true}, false)
		it := job.Items[0]
		if it.State != jobs.ItemSkipped || it.Message != "image removed" || it.Code != scanwire.ErrImageGone {
			t.Errorf("item = %+v, want skipped with the message image removed", it)
		}
		if _, ok, _ := f.store.ReadResult(testsupport.Context(t), k, "env-a"); ok {
			t.Error("a result was stored for an image that was gone")
		}
	})
	t.Run("another holder", func(t *testing.T) {
		f := newODFix(t, "env-a")
		k := storeKey(1)
		f.addClassic("env-a", "agent-a", k)
		f.addClassic("env-a", "agent-b", k)
		var first atomic.Bool
		gone := func(_ context.Context, call tunnel.ScanCall) (tunnel.ScanOutcome, error) {
			if first.CompareAndSwap(false, true) {
				return errOutcome(scanwire.ErrImageGone), nil
			}
			return okOutcome(k), nil
		}
		f.hub.script("agent-a", gone)
		f.hub.script("agent-b", gone)
		job := f.finished("env-a", ScanScope{All: true}, false)
		calls := f.hub.requests()
		if job.Items[0].State != jobs.ItemDone || len(calls) != 2 || calls[0].Agent == calls[1].Agent {
			t.Errorf("item = %+v after %+v, want it scanned on the other holder", job.Items[0], calls)
		}
	})
}
