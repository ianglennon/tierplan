// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// fakeCluster reads the swarm's nodes from a fake daemon.
type fakeCluster struct{ c *dockerx.Client }

func (f fakeCluster) ClusterRead(_ context.Context, _ string, fn func(*dockerx.Client) error) error {
	return fn(f.c)
}

// pullCall is one pull the gate asked for.
type pullCall struct{ Node, Ref string }

// placeFix is a gate over a swarm of fake nodes, each with an agent unless it is made without one.
type placeFix struct {
	*gateFix
	rows []dockertest.FakeNode

	mu    sync.Mutex
	pulls []pullCall
	// onPull, when set, answers a pull in place of the default, which puts the image on the node and says it did.
	onPull func(node, ref string) (bool, error)
	// keys are the key a pull of the image leaves on a node of the platform, by os/arch.
	keys map[string]Key
}

func newPlaceFix(t *testing.T) *placeFix {
	t.Helper()
	f := &placeFix{gateFix: newGateFix(t, "env-a"), keys: map[string]Key{}}
	f.keys["linux/amd64"] = storeKey(200)
	f.keys["linux/arm64"] = Key{Digest: storeKey(201).Digest, Platform: "linux/arm64"}
	return f
}

// node adds a swarm node named name whose swarm ID is "s-<name>" and whose agent is "agent-<name>", which can scan
// unless noAgent. engineArch is what the engine reports (x86_64, aarch64).
func (f *placeFix) node(name, role, engineArch string, noAgent bool) {
	f.t.Helper()
	f.rows = append(f.rows, dockertest.FakeNode{ID: "s-" + name, Hostname: name, Role: role, OS: "linux", Arch: engineArch})
	f.nodes.targets["s-"+name] = envs.NodeRef{ID: "agent-" + name, Name: name, Role: role, Arch: dockerx.OCIArch(engineArch)}
	if !noAgent {
		f.addAgent("agent-"+name, 1)
	}
	if role == "manager" && f.nodes.manager == "" {
		f.nodes.manager = "agent-" + name
	}
}

// ready starts the fake swarm the gate reads its nodes from.
func (f *placeFix) ready() {
	f.t.Helper()
	fake := dockertest.NewFake(f.t, dockertest.FakeConfig{SwarmState: "active", SwarmControl: true, NodeRows: f.rows})
	c, err := dockerx.New(fake)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = c.Close() })
	f.gate.Clusters = fakeCluster{c: c}
	f.start()
}

// holds puts the image on the node as the key.
func (f *placeFix) holds(name, ref string, k Key) {
	f.t.Helper()
	h := classicHolder("env-a", "agent-"+name, k)
	h.Names = []string{ref}
	cur := f.holdersOf("env-a")
	f.holders.set("env-a", append(cur, h)...)
	f.hub.mu.Lock()
	f.hub.images[h.InspectID] = k
	f.hub.mu.Unlock()
}

// pull is the request's Pull.
func (f *placeFix) pull(_ context.Context, node, ref string) (bool, error) {
	f.mu.Lock()
	f.pulls = append(f.pulls, pullCall{node, ref})
	hook := f.onPull
	f.mu.Unlock()
	if hook != nil {
		return hook(node, ref)
	}
	f.leave(node, ref)
	return true, nil
}

// leave is what a pull does: the image is on the node, as the key of the node's platform.
func (f *placeFix) leave(node, ref string) {
	f.t.Helper()
	name := node[len("agent-"):]
	for _, r := range f.rows {
		if r.Hostname == name {
			platform := "linux/" + dockerx.OCIArch(r.Arch)
			f.holds(name, ref, f.keys[platform])
		}
	}
}

func (f *placeFix) pullsMade() []pullCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]pullCall(nil), f.pulls...)
}

func (f *placeFix) request(images ...stackops.GateImage) stackops.GateRequest {
	return stackops.GateRequest{EnvID: "env-a", Subject: "web", SubjectKind: "stack", Images: images, Pull: f.pull}
}

// swarmImage is an image a swarm deploy hands over: on no node yet.
func swarmImage(constraints ...string) stackops.GateImage {
	return stackops.GateImage{Service: "web", Ref: gateRef, Constraints: constraints}
}

func TestGatePlaceUsesHolder(t *testing.T) {
	f := newPlaceFix(t)
	f.node("n1", "manager", "x86_64", false)
	f.node("n2", "worker", "x86_64", false)
	f.holds("n2", gateRef, f.keys["linux/amd64"])
	f.ready()

	sj := f.startJudgeReq(f.request(swarmImage()))
	job, v := f.finish(sj)
	if got := f.pullsMade(); len(got) != 0 {
		t.Fatalf("pulls = %v, want none: n2 holds the image", got)
	}
	if v.Outcome != stackops.GatePassed || len(v.Pulled) != 0 {
		t.Fatalf("verdict = %+v, want passed with nothing pulled", v)
	}
	row := oneRow(t, job)
	if row.ID != "scan:"+gateRef || row.Result[rkNode] != "n2" || row.Result[rkSource] != "new" || row.Result[rkOutcome] != "passed" {
		t.Errorf("row = %s %v, want one row scanned on n2", row.ID, row.Result)
	}
	if reqs := f.hub.requests(); len(reqs) != 1 || reqs[0].Agent != "agent-n2" {
		t.Errorf("requests = %+v, want one scan on agent-n2", reqs)
	}
}

func TestGatePlaceManagerFirst(t *testing.T) {
	f := newPlaceFix(t)
	f.node("n1", "manager", "x86_64", false)
	f.node("n2", "worker", "x86_64", false)
	f.ready()
	inPull, release := make(chan struct{}), make(chan struct{})
	f.onPull = func(node, ref string) (bool, error) {
		close(inPull)
		<-release
		f.leave(node, ref)
		return true, nil
	}

	sj := f.startJudgeReq(f.request(swarmImage()))
	testsupport.Await(t, "the pull to start", inPull)
	row := f.awaitRow(sj.id, "scan:"+gateRef, func(it jobs.Item) bool { return it.Result[rkPhase] == "pulling" })
	if row.Result[rkNode] != "n1" {
		t.Errorf("pulling row = %v, want the manager n1 named before the pull", row.Result)
	}
	close(release)
	job, v := f.finish(sj)
	if got := f.pullsMade(); len(got) != 1 || got[0] != (pullCall{"agent-n1", gateRef}) {
		t.Fatalf("pulls = %v, want one pull of the image on n1", got)
	}
	if len(v.Pulled) != 1 || v.Pulled[0] != (stackops.PulledImage{NodeID: "agent-n1", Ref: gateRef}) {
		t.Errorf("Pulled = %+v, want the pull on n1 in the ledger", v.Pulled)
	}
	if v.Outcome != stackops.GatePassed {
		t.Errorf("outcome = %q, want passed", v.Outcome)
	}
	if res := oneRow(t, job).Result; res[rkKey] != f.keys["linux/amd64"].Token() || res[rkNode] != "n1" || res[rkPhase] != "done" {
		t.Errorf("row = %v, want the key of the image the pull left on n1", res)
	}
}

func TestGatePlacePullFailureWarns(t *testing.T) {
	f := newPlaceFix(t)
	f.node("n1", "manager", "x86_64", false)
	f.ready()
	f.onPull = func(string, string) (bool, error) { return false, errors.New("unauthorized") }

	job, v := f.finish(f.startJudgeReq(f.request(swarmImage())))
	if v.Outcome != stackops.GateWarned || len(v.Pulled) != 0 {
		t.Fatalf("verdict = %+v, want warned and nothing pulled", v)
	}
	row := oneRow(t, job)
	if row.Result[rkReasonCode] != CodePullFailed || row.Result[rkOutcome] != stackops.GateWarned || row.Result[rkPhase] != "done" {
		t.Errorf("row = %v, want done, warned, pull_failed", row.Result)
	}
	if n := len(f.hub.requests()); n != 0 {
		t.Errorf("%d scans, want none", n)
	}
}

// occupy puts n scans of agent in flight for another environment, as the queue's own bookkeeping has them: the
// environment's own cap is not what the test is about.
func (f *placeFix) occupy(agent string, n int) {
	f.t.Helper()
	for i := range n {
		k := storeKey(500 + i)
		if _, err := f.svc.queue.Add(Request{Target: Target{Key: &k}, Scope: ScopeShared, EnvID: "env-other", Priority: PriorityPeriodic, Mode: ModeScan, Waiter: Waiter{ID: uint64(900 + i)}}); err != nil {
			f.t.Fatal(err)
		}
		if _, ok := f.svc.queue.Next(func(*Item, Load) Decision {
			return Decision{Assign: &Assignment{AgentID: agent, EnvID: "env-other", AgentCap: n}}
		}); !ok {
			f.t.Fatal("the queue did not start the item")
		}
	}
}

func TestGatePlaceLeastLoaded(t *testing.T) {
	f := newPlaceFix(t)
	f.node("m", "manager", "aarch64", false)
	f.node("w1", "worker", "x86_64", false)
	f.node("w2", "worker", "x86_64", false)
	f.occupy("agent-w1", 2)
	f.ready()

	f.finish(f.startJudgeReq(f.request(swarmImage("node.role==worker"))))
	if got := f.pullsMade(); len(got) != 1 || got[0].Node != "agent-w2" {
		t.Fatalf("pulls = %v, want one pull on w2, which has no scan in flight", got)
	}
}

func TestGatePlaceConstraintsLimitNodes(t *testing.T) {
	f := newPlaceFix(t)
	f.node("m", "manager", "x86_64", false)
	f.node("w1", "worker", "x86_64", false)
	f.ready()

	f.finish(f.startJudgeReq(f.request(swarmImage("node.role==worker"))))
	if got := f.pullsMade(); len(got) != 1 || got[0].Node != "agent-w1" {
		t.Fatalf("pulls = %v, want the pull on the worker: the constraint excludes the manager", got)
	}
}

func TestGatePlaceOneKeyPerPlatform(t *testing.T) {
	f := newPlaceFix(t)
	f.node("a1", "manager", "x86_64", false)
	f.node("r1", "worker", "aarch64", false)
	f.ready()
	f.hub.script("agent-r1", answer(criticalOutcome(f.keys["linux/arm64"]), nil))

	job, v := f.finish(f.startJudgeReq(f.request(swarmImage())))
	if got := f.pullsMade(); len(got) != 2 {
		t.Fatalf("pulls = %v, want one for each platform", got)
	}
	rows := rowsOf(job)
	amd, arm := rows["scan:"+gateRef+"|linux/amd64"], rows["scan:"+gateRef+"|linux/arm64"]
	if len(rows) != 2 || amd.ID == "" || arm.ID == "" {
		t.Fatalf("rows = %v, want one for each platform", rows)
	}
	if amd.Result[rkKey] != f.keys["linux/amd64"].Token() || amd.Result[rkOutcome] != "passed" {
		t.Errorf("amd64 row = %v, want its own key and passed", amd.Result)
	}
	if arm.Result[rkKey] != f.keys["linux/arm64"].Token() || arm.Result[rkOutcome] != "warned" {
		t.Errorf("arm64 row = %v, want its own key and warned", arm.Result)
	}
	if v.Outcome != stackops.GateWarned || len(v.Pulled) != 2 {
		t.Errorf("verdict = %+v, want the worse outcome and both pulls in the ledger", v)
	}
}

func TestGatePlaceManifestPlatforms(t *testing.T) {
	f := newPlaceFix(t)
	f.node("a1", "manager", "x86_64", false)
	f.node("r1", "worker", "aarch64", false)
	f.ready()

	img := swarmImage()
	img.Platforms = []string{"linux/amd64"}
	job, _ := f.finish(f.startJudgeReq(f.request(img)))
	if got := f.pullsMade(); len(got) != 1 || got[0].Node != "agent-a1" {
		t.Fatalf("pulls = %v, want only the amd64 node: the pin has no arm64", got)
	}
	if row := oneRow(t, job); row.ID != "scan:"+gateRef {
		t.Errorf("row = %s, want a single platform to leave the ID bare", row.ID)
	}
}

func TestGatePlaceNoCapableNode(t *testing.T) {
	f := newPlaceFix(t)
	f.node("a1", "manager", "x86_64", true)
	f.ready()

	job, v := f.finish(f.startJudgeReq(f.request(swarmImage())))
	if got := f.pullsMade(); len(got) != 0 {
		t.Fatalf("pulls = %v, want none: no agent can scan there", got)
	}
	if v.Outcome != stackops.GateWarned {
		t.Errorf("outcome = %q, want warned", v.Outcome)
	}
	row := oneRow(t, job)
	if row.Result[rkReasonCode] != ReasonNoCapableHolder || row.Result[rkPlatform] != "linux/amd64" || row.Result[rkOutcome] != "warned" {
		t.Errorf("row = %v, want warned, no_capable_holder, platform linux/amd64", row.Result)
	}
}

func TestGatePlaceLocalPin(t *testing.T) {
	f := newPlaceFix(t)
	f.node("m", "manager", "x86_64", false)
	f.node("w1", "worker", "x86_64", false)
	k := f.keys["linux/amd64"]
	f.holds("m", k.Digest, k)
	f.ready()

	img := stackops.GateImage{Service: "web", Ref: k.Digest, Local: true}
	job, v := f.finish(f.startJudgeReq(f.request(img)))
	if got := f.pullsMade(); len(got) != 0 {
		t.Fatalf("pulls = %v, want none for an image built on the manager", got)
	}
	if v.Outcome != stackops.GatePassed {
		t.Errorf("outcome = %q, want passed", v.Outcome)
	}
	if reqs := f.hub.requests(); len(reqs) != 1 || reqs[0].Agent != "agent-m" {
		t.Errorf("requests = %+v, want one scan on the manager's agent", reqs)
	}
	if res := oneRow(t, job).Result; res[rkKey] != k.Token() {
		t.Errorf("row = %v, want the manager's image", res)
	}
}

func TestGatePlaceArmVariant(t *testing.T) {
	f := newPlaceFix(t)
	f.node("r1", "manager", "aarch64", false)
	f.node("r2", "worker", "aarch64", false)
	v8 := Key{Digest: storeKey(210).Digest, Platform: "linux/arm64/v8"}
	bare := Key{Digest: storeKey(211).Digest, Platform: "linux/arm64"}
	f.holds("r1", gateRef, v8)
	f.holds("r2", gateRef, bare)
	f.ready()

	job, _ := f.finish(f.startJudgeReq(f.request(swarmImage())))
	if got := f.pullsMade(); len(got) != 0 {
		t.Fatalf("pulls = %v, want none: both nodes hold the image", got)
	}
	row := oneRow(t, job)
	if row.ID != "scan:"+gateRef || row.Result[rkKey] != v8.Token() || row.Result[rkPlatform] != "linux/arm64/v8" {
		t.Errorf("row = %s %v, want one row and one key, the holder's on r1", row.ID, row.Result)
	}
	if n := len(f.hub.requests()); n != 1 {
		t.Errorf("%d scans, want one", n)
	}
}
