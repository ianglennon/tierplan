// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"encoding/json"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/vulns"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// fakeGateNodes is the gate's view of an environment's nodes: the names it gives and the manager it names.
type fakeGateNodes struct {
	mu      sync.Mutex
	targets map[string]envs.NodeRef
	manager string
}

func (f *fakeGateNodes) SwarmNodeTargets(context.Context, string) (map[string]envs.NodeRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]envs.NodeRef{}
	for k, v := range f.targets {
		out[k] = v
	}
	return out, nil
}

func (f *fakeGateNodes) ManagerNodeID(context.Context, string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.manager, nil
}

// fakeIgnores is an IgnoreReader that answers with a fixed list.
type fakeIgnores []vulns.Ignore

func (f fakeIgnores) ActiveForEnv(context.Context, string, time.Time) ([]vulns.Ignore, error) {
	return []vulns.Ignore(f), nil
}

// gateFix is a Gate over a rig whose service is not running: a test starts it when it wants the queue served.
type gateFix struct {
	*rig
	jh    *jobs.Hub
	nodes *fakeGateNodes
	view  *Viewer
	gate  *Gate
	kinds map[string]string
	mu    sync.Mutex
}

func newGateFix(t *testing.T, envNames ...string) *gateFix {
	t.Helper()
	r := newRig(t, envNames...)
	for _, env := range envNames {
		r.setPolicy(env, Overrides{Enabled: ptr(true)})
	}
	jh := jobs.New(jobs.Options{Coalesce: time.Nanosecond})
	t.Cleanup(jh.Close)
	f := &gateFix{rig: r, jh: jh, nodes: &fakeGateNodes{targets: map[string]envs.NodeRef{}}, kinds: map[string]string{}}
	f.view = &Viewer{Service: r.svc, Store: r.store, Policy: r.cache, Now: r.clk.Now}
	f.gate = &Gate{
		Service: r.svc, Store: r.store, Holders: r.holders, Policies: r.cache, Viewer: f.view, Nodes: f.nodes, Clock: r.clk,
		Kind: func(_ context.Context, envID string) (string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if k, ok := f.kinds[envID]; ok {
				return k, nil
			}
			return envs.KindAgent, nil
		},
	}
	return f
}

func (f *gateFix) setKind(env, kind string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.kinds[env] = kind
}

// named gives the holders of agent in env the names.
func (f *gateFix) named(env, agent string, names ...string) {
	f.t.Helper()
	hs := f.holdersOf(env)
	for i := range hs {
		if hs[i].AgentID == agent {
			hs[i].Names = names
		}
	}
	f.holders.set(env, hs...)
}

// scanJob is a Judge running inside a job, as a deploy runs it.
type scanJob struct {
	id      string
	verdict <-chan stackops.GateVerdict
}

// startJudge runs Judge on req in a job whose one item is the scan step, and returns at once.
func (f *gateFix) startJudge(env string, images ...stackops.GateImage) scanJob {
	f.t.Helper()
	return f.startJudgeReq(stackops.GateRequest{EnvID: env, Subject: "web", SubjectKind: "stack", Images: images})
}

func (f *gateFix) startJudgeReq(req stackops.GateRequest) scanJob {
	f.t.Helper()
	out := make(chan stackops.GateVerdict, 1)
	job, err := f.jh.Start(jobs.Spec{
		Kind: "stack_deploy", EnvID: req.EnvID, Owner: "user:u1",
		Items: []jobs.ItemSpec{{ID: stackops.ItemScan, Label: "Check for vulnerabilities", Kind: stackops.KindStep}},
	}, func(ctx context.Context, r *jobs.Reporter) {
		v := f.gate.Judge(ctx, req, r)
		out <- v
		if v.Outcome == stackops.GateCancelled {
			r.Finish(stackops.ItemScan, jobs.ItemCancelled, jobs.CodeCancelled, "cancelled", nil)
			return
		}
		stackops.FinishScanOutcome(r, v)
	})
	if err != nil {
		f.t.Fatalf("Start: %v", err)
	}
	return scanJob{id: job.ID, verdict: out}
}

// judge runs Judge to its end and returns the finished job and the verdict.
func (f *gateFix) judge(env string, images ...stackops.GateImage) (jobs.Job, stackops.GateVerdict) {
	f.t.Helper()
	sj := f.startJudge(env, images...)
	return f.finish(sj)
}

func (f *gateFix) finish(sj scanJob) (jobs.Job, stackops.GateVerdict) {
	f.t.Helper()
	v := testsupport.Await(f.t, "the gate's verdict", sj.verdict)
	job, err := f.jh.Wait(testsupport.Context(f.t), sj.id)
	if err != nil {
		f.t.Fatalf("Wait: %v", err)
	}
	return job, v
}

// awaitRow waits on the job's events until the sub-row satisfies ok, and returns it.
func (f *gateFix) awaitRow(jobID, rowID string, ok func(jobs.Item) bool) jobs.Item {
	f.t.Helper()
	ctx := testsupport.Context(f.t)
	snap, ch, cancel, err := f.jh.Subscribe(ctx, jobID, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	defer cancel()
	for _, it := range snap.Items {
		if it.ID == rowID && ok(it) {
			return it
		}
	}
	for {
		select {
		case ev, open := <-ch:
			if !open {
				f.t.Fatalf("the job ended before row %s reached the wanted state", rowID)
			}
			if ev.Item != nil && ev.Item.ID == rowID && ok(*ev.Item) {
				return *ev.Item
			}
		case <-ctx.Done():
			f.t.Fatalf("row %s did not reach the wanted state: %v", rowID, ctx.Err())
		}
	}
}

// rowsOf are the sub-rows of the scan step, by ID.
func rowsOf(job jobs.Job) map[string]jobs.Item {
	out := map[string]jobs.Item{}
	for _, it := range job.Items {
		if it.Parent == stackops.ItemScan {
			out[it.ID] = it
		}
	}
	return out
}

// oneRow is the only sub-row of the scan step.
func oneRow(t *testing.T, job jobs.Job) jobs.Item {
	t.Helper()
	rows := rowsOf(job)
	if len(rows) != 1 {
		t.Fatalf("sub-rows = %v, want exactly one", rows)
	}
	for _, it := range rows {
		return it
	}
	return jobs.Item{}
}

// score is a finding of a CVSS v3 score from NVD.
func score(id, pkg string, v3 float64) scanwire.Finding {
	return scanwire.Finding{
		ID: id, Pkg: pkg, PkgType: "os", Installed: "1.0", Fixed: "1.1", Severity: "CRITICAL",
		CVSS: map[string]scanwire.CVSS{"nvd": {V3Score: v3, V3Vector: "CVSS:3.1/AV:N"}},
	}
}

const gateRef = "ghcr.io/acme/web:1"

// gateImageOn is the incoming image the deploy put on the nodes.
func gateImageOn(nodes ...string) stackops.GateImage {
	return stackops.GateImage{Service: "web", Ref: gateRef, Nodes: nodes}
}

// storeCurrent saves a scanned result of k for scope whose DB is the promoted one, made on node.
func (f *gateFix) storeCurrent(k Key, scope Scope, node string, fs ...scanwire.Finding) {
	f.t.Helper()
	in := saveInput(k, scope, f.clk.Now(), fs...)
	in.DBBuiltAt = ingestDBBuilt
	in.Source.NodeID = node
	if err := f.store.Save(testsupport.Context(f.t), in); err != nil {
		f.t.Fatal(err)
	}
}

func TestGatePolicy(t *testing.T) {
	f := newGateFix(t, "env-off", "env-local", "env-agent", "env-strict")
	f.setPolicy("env-off", Overrides{Enabled: ptr(false)})
	f.setPolicy("env-strict", Overrides{Enabled: ptr(true), BlockMin: ptr(75)})
	f.setKind("env-local", envs.KindLocal)
	ctx := testsupport.Context(t)

	if got := f.gate.Policy(ctx, "env-off"); got != (stackops.GatePolicy{Skip: stackops.SkipScanningOff}) {
		t.Errorf("scanning off: %+v, want not gated with skip scanning_off", got)
	}
	if got := f.gate.Policy(ctx, "env-local"); got != (stackops.GatePolicy{Skip: stackops.SkipAgentNeeded}) {
		t.Errorf("local socket: %+v, want not gated with skip agent_needed", got)
	}
	f.setKind("env-off", envs.KindLocal)
	if got := f.gate.Policy(ctx, "env-off"); got.Skip != stackops.SkipScanningOff {
		t.Errorf("a local environment with scanning off: skip = %q, want scanning_off first", got.Skip)
	}
	if got := f.gate.Policy(ctx, "env-agent"); got != (stackops.GatePolicy{Gated: true, BlockMin: 9.0}) {
		t.Errorf("agent environment: %+v, want gated, not blocking, BlockMin 9.0", got)
	}
	if got := f.gate.Policy(ctx, "env-strict"); !got.Gated || got.Blocking || got.OverrideAllowed || got.BlockMin != 7.5 {
		t.Errorf("an environment with its own threshold: %+v, want gated, not blocking, BlockMin 7.5", got)
	}
}

func TestGateReusesCurrentResult(t *testing.T) {
	f := newGateFix(t, "env-a")
	k := storeKey(1)
	f.addClassic("env-a", "agent-a", k)
	f.named("env-a", "agent-a", gateRef)
	f.nodes.targets["swarm-1"] = envs.NodeRef{ID: "agent-a", Name: "alpha"}
	f.storeCurrent(k, ScopeShared, "agent-a")

	job, v := f.judge("env-a", gateImageOn("agent-a"))
	if v.Outcome != stackops.GatePassed {
		t.Fatalf("outcome = %q, want passed", v.Outcome)
	}
	if n := len(f.hub.requests()); n != 0 {
		t.Fatalf("%d scans were asked for, want none for a current stored result", n)
	}
	if live := f.svc.Live("env-a"); len(live) != 0 {
		t.Fatalf("queue = %+v, want nothing submitted", live)
	}
	if job.State != jobs.JobDone {
		t.Fatalf("job = %s, want done: %+v", job.State, job.Items)
	}
	row := oneRow(t, job)
	if row.ID != "scan:"+gateRef || row.Parent != stackops.ItemScan || row.State != jobs.ItemDone {
		t.Fatalf("row = %+v, want scan:<ref> under the scan step, done", row)
	}
	res := row.Result
	want := map[string]string{
		rkPhase: "done", rkSource: "reused", rkOutcome: "passed", rkBlockCount: "0", rkNode: "alpha", rkKey: k.Token(),
		rkPlatform: k.Platform, rkImage: gateRef, rkRepository: "ghcr.io/acme/web", rkThreshold: "9.0", rkBadge: BadgeClean,
		rkScannedAt: f.clk.Now().UTC().Format(time.RFC3339), rkDBLevel: envs.VulnDBLevelCurrent,
	}
	for key, val := range want {
		if res[key] != val {
			t.Errorf("result[%s] = %q, want %q (result %v)", key, res[key], val, res)
		}
	}
	if res[rkReasonCode] != "" {
		t.Errorf("reasonCode = %q, want none", res[rkReasonCode])
	}
}

func TestGateVerdictMatchesEvaluate(t *testing.T) {
	f := newGateFix(t, "env-a")
	k := storeKey(2)
	f.addClassic("env-a", "agent-a", k)
	f.named("env-a", "agent-a", gateRef)
	unscored := scanwire.Finding{ID: "CVE-U", Pkg: "libu", PkgType: "os", Installed: "1", Severity: "UNKNOWN"}
	fs := []scanwire.Finding{
		score("CVE-9-0", "libz", 9.0), score("CVE-9-5", "libz", 9.5), score("CVE-8-9", "libz", 8.9),
		score("CVE-IGN", "libz", 9.8), unscored,
		score("CVE-9-1", "liba", 9.1), score("CVE-9-2", "libb", 9.2), score("CVE-9-3", "libc", 9.3), score("CVE-9-4", "libd", 9.4),
	}
	f.storeCurrent(k, ScopeShared, "agent-a", fs...)
	ignores := fakeIgnores{{ID: "ig-1", VulnID: "CVE-IGN", Reason: "accepted"}}
	f.view.Ignores = ignores

	// The same findings through vulns.Evaluate, which is the only thing that counts.
	want := vulns.Evaluate(fs, vulns.Input{
		Thresholds:   vulns.DefaultThresholds(),
		Ignores:      vulns.NewIgnoreSet(ignores, "env-a", f.clk.Now()),
		Repositories: repositoriesOf([]string{gateRef}),
	})
	if want.Summary.Block != 6 {
		t.Fatalf("the fixture's own block count = %d, want 6 (the ignore and the unscored finding do not count)", want.Summary.Block)
	}

	job, v := f.judge("env-a", gateImageOn("agent-a"))
	row := oneRow(t, job)
	if got := row.Result[rkBlockCount]; got != strconv.Itoa(want.Summary.Block) {
		t.Errorf("blockCount = %q, want Evaluate's Summary.Block %d", got, want.Summary.Block)
	}
	if v.Outcome != stackops.GateWarned || row.Result[rkOutcome] != stackops.GateWarned {
		t.Errorf("outcome = %q / %q, want warned for a key with findings at or above the threshold", v.Outcome, row.Result[rkOutcome])
	}
	if row.Result[rkFindingsN] != "6" {
		t.Errorf("findingsTotal = %q, want 6", row.Result[rkFindingsN])
	}
	var lines []struct {
		ID        string  `json:"id"`
		Package   string  `json:"package"`
		Installed string  `json:"installed"`
		Score     float64 `json:"score"`
	}
	if err := json.Unmarshal([]byte(row.Result[rkFindings]), &lines); err != nil {
		t.Fatalf("findings = %q: %v", row.Result[rkFindings], err)
	}
	// The blocking findings by score, highest first, five at most; the 8.9, the ignored and the unscored ones are not among them.
	wantIDs := []string{"CVE-9-5", "CVE-9-4", "CVE-9-3", "CVE-9-2", "CVE-9-1"}
	if len(lines) != len(wantIDs) {
		t.Fatalf("%d finding lines, want %d: %+v", len(lines), len(wantIDs), lines)
	}
	for i, id := range wantIDs {
		if lines[i].ID != id {
			t.Errorf("finding %d = %s, want %s", i, lines[i].ID, id)
		}
	}
	if lines[0].Score != 9.5 || lines[0].Package != "libz" || lines[0].Installed != "1.0" {
		t.Errorf("first finding = %+v, want 9.5 libz 1.0", lines[0])
	}
	var verdict struct {
		BlockMin float64 `json:"blockMin"`
		Block    int     `json:"block"`
		Ignored  int     `json:"ignored"`
		Unscored int     `json:"unscored"`
	}
	if err := json.Unmarshal([]byte(row.Result[rkVerdict]), &verdict); err != nil {
		t.Fatalf("verdict = %q: %v", row.Result[rkVerdict], err)
	}
	if verdict.Block != want.Summary.Block || verdict.Ignored != 1 || verdict.Unscored != 1 || verdict.BlockMin != 9.0 {
		t.Errorf("verdict = %+v, want Evaluate's counts", verdict)
	}
}
