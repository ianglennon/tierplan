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
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/internal/vulns"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
)

// fakeGateNodes is the gate's view of an environment's nodes: the names it gives and the manager it names.
type fakeGateNodes struct {
	mu      sync.Mutex
	targets map[string]envs.NodeRef
	// names maps a node ID, as WriteOnNode takes it, to a name for a node that is no swarm node: a standalone host.
	names   map[string]string
	manager string
}

func (f *fakeGateNodes) NodeNames(context.Context, string) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]string{}
	for _, v := range f.targets {
		out[v.ID] = v.Name
	}
	for k, v := range f.names {
		out[k] = v
	}
	return out, nil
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
	f := &gateFix{rig: r, jh: jh, nodes: &fakeGateNodes{targets: map[string]envs.NodeRef{}, names: map[string]string{}}, kinds: map[string]string{}}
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
	if got := f.gate.Policy(ctx, "env-agent"); got != (stackops.GatePolicy{Gated: true, OverrideAllowed: true, BlockMin: 9.0}) {
		t.Errorf("agent environment: %+v, want gated, not blocking, overrides allowed, BlockMin 9.0", got)
	}
	if got := f.gate.Policy(ctx, "env-strict"); !got.Gated || got.Blocking || !got.OverrideAllowed || got.BlockMin != 7.5 {
		t.Errorf("an environment with its own threshold: %+v, want gated, not blocking, overrides allowed, BlockMin 7.5", got)
	}
}

// The gate's Policy reports the effective blocking (scanning on and block_enabled on, D-02) and the effective
// override_allowed; scanning off and a local socket answer neither, whatever is stored (D-03).
func TestGatePolicyReportsSwitches(t *testing.T) {
	f := newGateFix(t, "env-block", "env-noover", "env-off", "env-local", "env-default")
	f.setPolicy("env-block", Overrides{Enabled: ptr(true), BlockEnabled: ptr(true), BlockMin: ptr(80)})
	f.setPolicy("env-noover", Overrides{Enabled: ptr(true), BlockEnabled: ptr(true), OverrideAllowed: ptr(false)})
	f.setPolicy("env-off", Overrides{Enabled: ptr(false), BlockEnabled: ptr(true)})
	f.setPolicy("env-local", Overrides{Enabled: ptr(true), BlockEnabled: ptr(true)})
	f.setPolicy("env-default", Overrides{Enabled: ptr(true)})
	f.setKind("env-local", envs.KindLocal)
	ctx := testsupport.Context(t)

	if got := f.gate.Policy(ctx, "env-block"); got != (stackops.GatePolicy{Gated: true, Blocking: true, OverrideAllowed: true, BlockMin: 8.0}) {
		t.Errorf("scanning on and blocking on: %+v, want gated and blocking with overrides allowed", got)
	}
	if got := f.gate.Policy(ctx, "env-noover"); !got.Gated || !got.Blocking || got.OverrideAllowed {
		t.Errorf("overrides off: %+v, want gated, blocking, no overrides", got)
	}
	if got := f.gate.Policy(ctx, "env-off"); got != (stackops.GatePolicy{Skip: stackops.SkipScanningOff}) {
		t.Errorf("scanning off with block_enabled on: %+v, want not gated and not blocking", got)
	}
	if got := f.gate.Policy(ctx, "env-local"); got != (stackops.GatePolicy{Skip: stackops.SkipAgentNeeded}) {
		t.Errorf("a local socket with block_enabled on: %+v, want not gated and not blocking", got)
	}
	if got := f.gate.Policy(ctx, "env-default"); got.Blocking || !got.OverrideAllowed {
		t.Errorf("an environment that follows the defaults: %+v, want not blocking, overrides allowed", got)
	}
	// Turning scanning back on restores the stored blocking (D-02).
	f.setPolicy("env-off", Overrides{Enabled: ptr(true), BlockEnabled: ptr(true)})
	if got := f.gate.Policy(ctx, "env-off"); !got.Gated || !got.Blocking {
		t.Errorf("scanning back on: %+v, want gated and blocking again", got)
	}
}

// Review reads the same Policy answer, so an environment that blocks reviews as blocking and one whose scanning is
// off, whatever it stores, reviews as neither (plan 09 wrapped Review over Policy for this).
func TestGateReviewReadsTheEffectiveBlocking(t *testing.T) {
	f := newGateFix(t, "env-block", "env-off")
	f.setPolicy("env-block", Overrides{Enabled: ptr(true), BlockEnabled: ptr(true), OverrideAllowed: ptr(false)})
	f.setPolicy("env-off", Overrides{Enabled: ptr(false), BlockEnabled: ptr(true)})
	ctx := testsupport.Context(t)
	if got := f.gate.Review(ctx, "env-block", nil); !got.Gated || !got.Blocking || got.OverrideAllowed {
		t.Errorf("a blocking environment reviews as %+v, want gated and blocking with no overrides", got)
	}
	if got := f.gate.Review(ctx, "env-off", nil); got.Gated || got.Blocking {
		t.Errorf("an environment with scanning off reviews as %+v, want not gated and not blocking", got)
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

// criticalOutcome is a scan of k that found one finding at 9.4, which counts for the gate at the default threshold.
func criticalOutcome(k Key) tunnel.ScanOutcome {
	return ingestOutcome(ingestReport(k, score("CVE-9-4", "libz", 9.4)), nil)
}

// hold is a hub step that reports progress, waits for the test between frames, and ends with out.
func hold(out tunnel.ScanOutcome, frames ...heldFrame) hubStep {
	return func(ctx context.Context, call tunnel.ScanCall) (tunnel.ScanOutcome, error) {
		for _, fr := range frames {
			call.Progress(fr.progress)
			if fr.until != nil {
				select {
				case <-fr.until:
				case <-ctx.Done():
					return tunnel.ScanOutcome{}, ctx.Err()
				}
			}
		}
		return out, nil
	}
}

// heldFrame is one progress frame of the agent, and the channel the step then waits on.
type heldFrame struct {
	progress scanwire.ScanProgress
	until    chan struct{}
}

func TestGateScansAtGatePriority(t *testing.T) {
	f := newGateFix(t, "env-a")
	k := storeKey(3)
	f.addClassic("env-a", "agent-a", k)
	f.named("env-a", "agent-a", gateRef)
	f.nodes.names["agent-a"] = "alpha" // a standalone host: no swarm node maps to it
	queued, running := make(chan struct{}), make(chan struct{})
	f.hub.script("agent-a", hold(criticalOutcome(k),
		heldFrame{progress: scanwire.ScanProgress{State: scanwire.StateQueued, QueuePosition: 2}, until: queued},
		heldFrame{progress: scanwire.ScanProgress{State: scanwire.StateScanning}, until: running},
	))
	f.start()

	sj := f.startJudge("env-a", gateImageOn("agent-a"))
	rowID := "scan:" + gateRef
	waiting := f.awaitRow(sj.id, rowID, func(it jobs.Item) bool { return it.Result[rkPhase] == "queued" })
	if waiting.Result[rkQueuedBehind] != "2" {
		t.Errorf("queued row = %v, want queuedBehind 2", waiting.Result)
	}

	// The item is in the queue once, for the gate, as a full scan, in the scope the environment's results are shared in.
	live := f.svc.Live("env-a")
	if len(live) != 1 || live[0].Priority != PriorityGate || live[0].Mode != ModeScan || live[0].Scope != ScopeShared ||
		live[0].Target.Key == nil || *live[0].Target.Key != k {
		t.Fatalf("queue = %+v, want one gate-priority full scan of the key in the shared scope", live)
	}

	close(queued)
	scanning := f.awaitRow(sj.id, rowID, func(it jobs.Item) bool { return it.Result[rkPhase] == "scanning" })
	if scanning.Result[rkNode] != "alpha" || scanning.Result[rkStartedAt] != f.clk.Now().UTC().Format(time.RFC3339) {
		t.Errorf("scanning row = %v, want the assignment's node alpha and startedAt now", scanning.Result)
	}
	close(running)

	job, v := f.finish(sj)
	if v.Outcome != stackops.GateWarned {
		t.Fatalf("outcome = %q, want warned: the gate is advisory and the key has a blocking finding", v.Outcome)
	}
	row := oneRow(t, job)
	want := map[string]string{
		rkPhase: "done", rkSource: "new", rkOutcome: "warned", rkBlockCount: "1", rkBadge: BadgeVulnerable, rkKey: k.Token(),
		rkFindingsN: "1", rkThreshold: "9.0", rkNode: "alpha",
	}
	for key, val := range want {
		if row.Result[key] != val {
			t.Errorf("result[%s] = %q, want %q (result %v)", key, row.Result[key], val, row.Result)
		}
	}
	if job.State != jobs.JobDone {
		t.Errorf("job = %s, want done", job.State)
	}
	if reqs := f.hub.requests(); len(reqs) != 1 || reqs[0].Call.Request.Mode == scanwire.ModeRematch {
		t.Errorf("requests = %+v, want one full scan", reqs)
	}
}

func TestGateScopeFollowsShareResults(t *testing.T) {
	f := newGateFix(t, "env-a")
	f.setPolicy("env-a", Overrides{Enabled: ptr(true), ShareResults: ptr(false)})
	k := storeKey(4)
	f.addClassic("env-a", "agent-a", k)
	f.named("env-a", "agent-a", gateRef)

	sj := f.startJudge("env-a", gateImageOn("agent-a"))
	f.awaitRow(sj.id, "scan:"+gateRef, func(jobs.Item) bool { return true })
	live := f.svc.Live("env-a")
	if len(live) != 1 || live[0].Scope != Scope("env-a") {
		t.Fatalf("queue = %+v, want the scan in the environment's own scope", live)
	}
	f.start()
	if _, v := f.finish(sj); v.Outcome != stackops.GatePassed {
		t.Errorf("outcome = %q, want passed", v.Outcome)
	}
}

func TestGateAttachesToInFlightScan(t *testing.T) {
	f := newGateFix(t, "env-a", "env-b")
	k := storeKey(5)
	f.addClassic("env-a", "agent-a", k)
	f.named("env-a", "agent-a", gateRef)
	f.addClassic("env-b", "agent-b", k)
	f.named("env-b", "agent-b", gateRef)
	holdA, holdB := f.hub.holdAgent("agent-a"), f.hub.holdAgent("agent-b")
	f.hub.script("agent-a", answer(criticalOutcome(k), nil))
	f.hub.script("agent-b", answer(criticalOutcome(k), nil))
	f.start()

	first := f.startJudge("env-a", gateImageOn("agent-a"))
	testsupport.Await(t, "the scan to start", f.hub.started)
	second := f.startJudge("env-b", gateImageOn("agent-b"))
	f.awaitRow(second.id, "scan:"+gateRef, func(jobs.Item) bool { return true })
	close(holdA)
	close(holdB)

	jobA, vA := f.finish(first)
	jobB, vB := f.finish(second)
	if n := len(f.hub.requests()); n != 1 {
		t.Fatalf("%d scans ran, want one for two requests of the same key", n)
	}
	for name, got := range map[string]struct {
		job jobs.Job
		v   stackops.GateVerdict
	}{"first": {jobA, vA}, "second": {jobB, vB}} {
		row := oneRow(t, got.job)
		if got.v.Outcome != stackops.GateWarned || row.Result[rkBlockCount] != "1" || row.Result[rkSource] != "new" {
			t.Errorf("%s: outcome %q, row %v; want both to receive the one scan's verdict", name, got.v.Outcome, row.Result)
		}
	}
}

func TestGateUnverifiedWarnsWhenAdvisory(t *testing.T) {
	failed := func(code string) func(*gateFix, Key) {
		return func(f *gateFix, k Key) {
			f.addClassic("env-a", "agent-a", k)
			f.hub.script("agent-a", answer(errOutcome(code), nil))
		}
	}
	cases := []struct {
		name  string
		code  string
		setup func(*gateFix, Key)
	}{
		{"db_missing", scanwire.ErrDBMissing, failed(scanwire.ErrDBMissing)},
		{"db_schema", scanwire.ErrDBSchema, failed(scanwire.ErrDBSchema)},
		{"too_large", scanwire.ErrTooLarge, failed(scanwire.ErrTooLarge)},
		{"resource_limit", scanwire.ErrResourceLimit, failed(scanwire.ErrResourceLimit)},
		{"result_too_large", scanwire.ErrResultTooLarge, failed(scanwire.ErrResultTooLarge)},
		{"scanner_error", scanwire.ErrScannerError, failed(scanwire.ErrScannerError)},
		{"no_capable_holder", ReasonNoCapableHolder, func(f *gateFix, k Key) {
			f.addClassic("env-a", "agent-a", k)
			hs := f.holdersOf("env-a")
			hs[0].Connected = false
			f.holders.set("env-a", hs...)
		}},
		{"agent_needs_update", ReasonAgentNeedsUpdate, func(f *gateFix, k Key) {
			f.holders.set("env-a", classicHolder("env-a", "agent-a", k))
		}},
		{"disabled_by_host", ReasonDisabledByHost, func(f *gateFix, k Key) {
			f.addClassic("env-a", "agent-a", k)
			f.hub.mu.Lock()
			v := f.hub.views["agent-a"]
			v.Facts.State = wire.ScanStateDisabledByHost
			f.hub.views["agent-a"] = v
			f.hub.mu.Unlock()
		}},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newGateFix(t, "env-a")
			k := storeKey(100 + i)
			tc.setup(f, k)
			f.named("env-a", "agent-a", gateRef)
			f.start()
			job, v := f.judge("env-a", gateImageOn("agent-a"))
			if v.Outcome != stackops.GateWarned {
				t.Fatalf("outcome = %q, want warned: with blocking off nothing is refused", v.Outcome)
			}
			row := oneRow(t, job)
			if row.State != jobs.ItemDone || row.Result[rkOutcome] != stackops.GateWarned || row.Result[rkReasonCode] != tc.code ||
				row.Result[rkPhase] != "done" {
				t.Errorf("row = %s %v, want done, warned, reasonCode %s", row.State, row.Result, tc.code)
			}
			if job.State != jobs.JobDone {
				t.Errorf("job = %s, want done so the switch goes on", job.State)
			}
		})
	}
}

func TestGateCancelCancelsOnlyItsWait(t *testing.T) {
	const ref1, ref2 = "ghcr.io/acme/one:1", "ghcr.io/acme/two:1"
	f := newGateFix(t, "env-a", "env-b")
	k1, k2 := storeKey(6), storeKey(7)
	f.addClassic("env-a", "agent-1", k1)
	f.named("env-a", "agent-1", ref1)
	f.addClassic("env-a", "agent-2", k2)
	f.named("env-a", "agent-2", ref2)
	f.addClassic("env-b", "agent-3", k2)
	f.named("env-b", "agent-3", ref2)
	image := func(ref string, node string) stackops.GateImage {
		return stackops.GateImage{Service: "svc", Ref: ref, Nodes: []string{node}}
	}

	// The service is not running, so every request waits in the queue.
	j1 := f.startJudge("env-a", image(ref1, "agent-1"))
	j2 := f.startJudge("env-a", image(ref2, "agent-2"))
	j3 := f.startJudge("env-b", image(ref2, "agent-3"))
	for _, c := range []struct {
		id  string
		ref string
	}{{j1.id, ref1}, {j2.id, ref2}, {j3.id, ref2}} {
		f.awaitRow(c.id, "scan:"+c.ref, func(jobs.Item) bool { return true })
	}
	if live := f.svc.Live("env-a"); len(live) != 2 {
		t.Fatalf("queue = %+v, want two items for env-a", live)
	}

	// Cancelling the request that alone wants k1 takes its item out of the queue.
	if err := f.jh.Cancel(j1.id); err != nil {
		t.Fatal(err)
	}
	if v := testsupport.Await(t, "the cancelled gate to return", j1.verdict); v.Outcome != stackops.GateCancelled {
		t.Fatalf("outcome = %q, want cancelled", v.Outcome)
	}
	live := f.svc.Live("env-a")
	if len(live) != 1 || live[0].Target.Key == nil || *live[0].Target.Key != k2 {
		t.Fatalf("queue = %+v, want only the item of k2 left", live)
	}

	// Cancelling one of the two requests that want k2 leaves the item for the other.
	if err := f.jh.Cancel(j2.id); err != nil {
		t.Fatal(err)
	}
	if v := testsupport.Await(t, "the cancelled gate to return", j2.verdict); v.Outcome != stackops.GateCancelled {
		t.Fatalf("outcome = %q, want cancelled", v.Outcome)
	}
	if live := f.svc.Live("env-b"); len(live) != 1 || live[0].Target.Key == nil || *live[0].Target.Key != k2 {
		t.Fatalf("queue = %+v, want the item of k2 kept for the request that did not cancel", live)
	}

	f.hub.script("agent-3", answer(criticalOutcome(k2), nil))
	f.start()
	job, v := f.finish(j3)
	if v.Outcome != stackops.GateWarned || oneRow(t, job).Result[rkBlockCount] != "1" {
		t.Fatalf("outcome = %q, row %v; want the remaining request to receive its outcome", v.Outcome, oneRow(t, job).Result)
	}
	if n := len(f.hub.requests()); n != 1 {
		t.Errorf("%d scans ran, want one (k2): k1 was cancelled before it started", n)
	}
	j1job, err := f.jh.Wait(testsupport.Context(t), j1.id)
	if err != nil {
		t.Fatal(err)
	}
	if row := oneRow(t, j1job); row.State == jobs.ItemWaiting || row.State == jobs.ItemRunning {
		t.Errorf("the cancelled call left its sub-row %s, want it ended", row.State)
	}
}

// The gate's budget outlasts the longest scan an agent runs for it (D-06): the agent's own ceiling for a scan is
// agent/internal/scan/limits.go, and scanwire.DefaultBudgetSeconds is the budget the server sends when its policy sets
// none. The scan is allowed that and deadlineSlack (the server's hard deadline) before the server gives up on it, so a
// gate that ended sooner would warn about a scan that was still within its own time.
func TestGateBudgetExceedsAgentBudget(t *testing.T) {
	if floor := time.Duration(scanwire.DefaultBudgetSeconds)*time.Second + deadlineSlack; GateBudget <= floor {
		t.Fatalf("GateBudget = %v, want more than the scan's budget and its slack, %v", GateBudget, floor)
	}
	if GateBudget != 15*time.Minute {
		t.Errorf("GateBudget = %v, want 15 minutes (D-06)", GateBudget)
	}
}

func TestGateTimeoutAdvisoryKeepsScan(t *testing.T) {
	f := newGateFix(t, "env-a")
	k := storeKey(8)
	f.addClassic("env-a", "agent-a", k)
	f.named("env-a", "agent-a", gateRef)
	stored := make(chan Key, 1)
	f.svc.OnStored = func(k Key, _ Scope) { stored <- k }

	// The service is not running, so the scan waits in the queue for the whole budget.
	sj := f.startJudge("env-a", gateImageOn("agent-a"))
	f.awaitRow(sj.id, "scan:"+gateRef, func(jobs.Item) bool { return true })
	f.clk.Advance(GateBudget)

	job, v := f.finish(sj)
	if v.Outcome != stackops.GateWarned {
		t.Fatalf("outcome = %q, want warned: a timeout is advisory", v.Outcome)
	}
	row := oneRow(t, job)
	if row.State != jobs.ItemDone || row.Result[rkOutcome] != stackops.GateWarned || row.Result[rkReasonCode] != CodeGateTimeout ||
		row.Result[rkPhase] != "done" {
		t.Errorf("row = %s %v, want done, warned, gate_timeout", row.State, row.Result)
	}
	if job.State != jobs.JobDone {
		t.Errorf("job = %s, want done so the deploy goes on", job.State)
	}

	// The timeout did not cancel the scan: its waiter is still in the queue, and when the service runs its result lands.
	if live := f.svc.Live("env-a"); len(live) != 1 {
		t.Fatalf("queue = %+v, want the item kept", live)
	}
	f.start()
	if got := testsupport.Await(t, "the scan's result to be stored", stored); got != k {
		t.Fatalf("stored %v, want %v", got, k)
	}
	if _, found, err := f.store.ReadResult(testsupport.Context(t), k, "env-a"); err != nil || !found {
		t.Errorf("stored result = %v, %v; want the result to have landed", found, err)
	}
}

func TestGateBudgetCancelsGateContext(t *testing.T) {
	f := newGateFix(t, "env-a")
	pulling := make(chan context.Context, 1)
	pull := func(ctx context.Context, _, _ string) (bool, error) {
		pulling <- ctx
		<-ctx.Done()
		return false, ctx.Err()
	}
	// The image is on no node's list yet, so the gate asks for it to be pulled, and the pull never ends by itself.
	sj := f.startJudgeReq(stackops.GateRequest{
		EnvID: "env-a", Subject: "web", SubjectKind: "stack", Pull: pull, Images: []stackops.GateImage{gateImageOn("agent-a")},
	})
	pullCtx := testsupport.Await(t, "the pull to start", pulling)
	if err := pullCtx.Err(); err != nil {
		t.Fatalf("the pull's context ended before the budget did: %v", err)
	}
	f.clk.Advance(GateBudget)
	testsupport.Await(t, "the pull's context to end with the budget", pullCtx.Done())

	job, v := f.finish(sj)
	if v.Outcome != stackops.GateWarned {
		t.Fatalf("outcome = %q, want warned", v.Outcome)
	}
	if row := oneRow(t, job); row.Result[rkReasonCode] != CodeGateTimeout || row.Result[rkOutcome] != stackops.GateWarned {
		t.Errorf("row = %v, want warned with gate_timeout", row.Result)
	}
	if job.State != jobs.JobDone {
		t.Errorf("job = %s, want done: the budget ends the gate, not the job", job.State)
	}
}

func TestGateStaleDBResultCounts(t *testing.T) {
	for _, tc := range []struct {
		name  string
		age   time.Duration
		level string
		days  string
	}{
		{"stale", 4 * 24 * time.Hour, envs.VulnDBLevelStale, "4"},
		{"escalated", 8 * 24 * time.Hour, envs.VulnDBLevelEscalated, "8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGateFix(t, "env-a")
			k := storeKey(9)
			f.addClassic("env-a", "agent-a", k)
			f.named("env-a", "agent-a", gateRef)
			// The result's DB is the promoted one, built a few days ago: nothing newer exists to match against.
			f.storeCurrent(k, ScopeShared, "agent-a", score("CVE-9-4", "libz", 9.4))
			f.clk.Advance(tc.age)

			job, v := f.judge("env-a", gateImageOn("agent-a"))
			if n := len(f.hub.requests()); n != 0 {
				t.Fatalf("%d scans, want the stale-DB result to be used as it is", n)
			}
			row := oneRow(t, job)
			if row.Result[rkSource] != "reused" || row.Result[rkDBLevel] != tc.level || row.Result[rkDBAgeDays] != tc.days {
				t.Errorf("row = %v, want reused with dbLevel %s and dbAgeDays %s", row.Result, tc.level, tc.days)
			}
			if row.Result[rkBlockCount] != "1" || v.Outcome != stackops.GateWarned || row.Result[rkBadge] != BadgeVulnerable {
				t.Errorf("outcome %q, row %v; want its findings to count", v.Outcome, row.Result)
			}
		})
	}
}
