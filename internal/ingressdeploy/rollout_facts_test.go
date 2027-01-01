// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package ingressdeploy_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/ingress"
	"github.com/ianglennon/tierplan/internal/ingressdeploy"
	"github.com/ianglennon/tierplan/internal/ingresshub"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

var (
	factDigest = "sha256:" + strings.Repeat("0123456789abcdef", 4)
	factImage  = ingressdeploy.ImageRepository + ":1.2.3@" + factDigest
	// factSeen is when the nodes of the facts' tests were last heard from.
	factSeen = time.Date(2026, 11, 21, 11, 59, 30, 0, time.UTC)
)

// factNodes lists the ingress nodes a test writes by hand.
type factNodes struct{ rows []ingresshub.Node }

func (n *factNodes) ListNodes(context.Context, string) ([]ingresshub.Node, error) { return n.rows, nil }

// factNode is an enrolled proxy that is healthy and on the current bundle.
func factNode(id, swarmNodeID, name, version string) ingresshub.Node {
	return ingresshub.Node{
		ID: id, SwarmNodeID: swarmNodeID, Name: name, Status: "active", Version: version, Health: "ok",
		AppliedBundleID: "bundle-1", LastSeenAt: factSeen,
	}
}

// factEngine fails the reads with err when it is set, and remembers whether the last read had a deadline.
type factEngine struct {
	ingressdeploy.Engine
	err     error
	bounded bool
}

func (e *factEngine) ClusterRead(ctx context.Context, envID string, fn func(*dockerx.Client) error) error {
	_, e.bounded = ctx.Deadline()
	if e.err != nil {
		return e.err
	}
	return e.Engine.ClusterRead(ctx, envID, fn)
}

func (e *factEngine) OnNode(ctx context.Context, envID, nodeID string, fn func(*dockerx.Client) error) error {
	_, e.bounded = ctx.Deadline()
	if e.err != nil {
		return e.err
	}
	return e.Engine.OnNode(ctx, envID, nodeID, fn)
}

// factDeps gives a deployer the nodes, the current bundle and live sessions for all of them.
func factDeps(nodes *factNodes) func(*ingressdeploy.Deps) {
	return func(d *ingressdeploy.Deps) {
		d.Nodes = nodes
		d.CurrentBundle = func(string) (string, bool) { return "bundle-1", true }
		d.Live = func(id string) bool { return id != "proxy-gone" }
	}
}

// factRig is a swarm of two nodes with ingress on, whose proxy service runs factImage on both.
type factRig struct {
	*rig
	nodes  *factNodes
	engine *factEngine
}

func newFactRig(t *testing.T, rows ...dockertest.FakeNode) *factRig {
	t.Helper()
	if len(rows) == 0 {
		rows = []dockertest.FakeNode{{ID: "node-1", Hostname: "manager-1", Role: "manager", Leader: true}, {ID: "node-2", Hostname: "worker-1"}}
	}
	nodes := &factNodes{rows: []ingresshub.Node{factNode("proxy-1", "node-1", "manager-1", "v1.2.3")}}
	engine := &factEngine{}
	r := enabledRig(t, rigOptions{
		config: func(c *dockertest.FakeConfig) { c.NodeRows, c.TasksFollowWrites = rows, true },
		deps: func(d *ingressdeploy.Deps) {
			factDeps(nodes)(d)
			engine.Engine = d.Engine
			d.Engine = engine
		},
	})
	live := r.liveSpec()
	live.TaskTemplate.ContainerSpec.Image = factImage
	if !r.fake.ReplaceServiceSpec(ingress.ServiceName, live) {
		t.Fatal("could not change the live service")
	}
	return &factRig{rig: r, nodes: nodes, engine: engine}
}

// readFacts reads the facts and fails on an error. The tasks come in the order of their nodes and images, so that a test
// can compare them.
func readFacts(t *testing.T, r *rig, kind rollout.Kind) rollout.ServiceFacts {
	t.Helper()
	before := len(r.fake.Writes())
	f, err := r.svc.RolloutFacts(testsupport.Context(t), r.envID, kind)
	if err != nil {
		t.Fatalf("RolloutFacts: %v", err)
	}
	if got := r.fake.Writes(); len(got) != before {
		t.Fatalf("a read wrote %v", got[before:])
	}
	slices.SortFunc(f.Tasks, func(a, b rollout.TaskFact) int {
		return cmp.Or(cmp.Compare(a.NodeID, b.NodeID), cmp.Compare(a.Image, b.Image))
	})
	return f
}

func wantFacts(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s =\n %+v\nwant\n %+v", what, got, want)
	}
}

// runsFact is the fact of a task that runs as it should.
func runsFact(node, image string) rollout.TaskFact {
	return rollout.TaskFact{
		NodeID: node, Image: image, State: rollout.TaskRunning, WantedRunning: true, Running: true, Started: true,
	}
}

// TestRolloutFacts: one read says everything a verdict on a proxy or keepalived service needs (D-18, D-19), takes the
// engine's words no further than a word of its own, and writes nothing.
func TestRolloutFacts(t *testing.T) {
	t.Run("the proxy of a swarm", func(t *testing.T) {
		r := newFactRig(t)
		unwell := factNode("proxy-2", "node-2", "worker-1", "v1.2.2")
		unwell.Health = "unhealthy"
		revoked := factNode("proxy-9", "node-9", "old-1", "v1.0.0")
		revoked.Status = "revoked"
		r.nodes.rows = append(r.nodes.rows, unwell, revoked)
		r.fake.SetUpdateState(ingress.ServiceName, "completed", "update completed")
		d, _ := r.service()

		f := readFacts(t, r.rig, rollout.KindProxy)
		wantFacts(t, "the facts", f, rollout.ServiceFacts{
			ID: d.ID, Name: ingress.ServiceName, Version: d.Version, Image: factImage, Digest: factDigest,
			Update: rollout.UpdateCompleted,
			Tasks:  []rollout.TaskFact{runsFact("node-1", factImage), runsFact("node-2", factImage)},
			Nodes: []rollout.NodeFact{
				{ID: "proxy-1", SwarmNodeID: "node-1", Name: "manager-1", Connected: true, Version: "v1.2.3", Ready: true, LastSeen: factSeen},
				{ID: "proxy-2", SwarmNodeID: "node-2", Name: "worker-1", Connected: true, Version: "v1.2.2", LastSeen: factSeen},
			},
		})
		if d.Version == 0 || d.ID == "" {
			t.Fatalf("the service has ID %q and version %d", d.ID, d.Version)
		}
		if !r.engine.bounded {
			t.Error("the read of the swarm had no deadline")
		}
	})

	t.Run("a node without a live session", func(t *testing.T) {
		r := newFactRig(t)
		r.nodes.rows = []ingresshub.Node{factNode("proxy-gone", "node-1", "manager-1", "v1.2.3")}
		n := readFacts(t, r.rig, rollout.KindProxy).Nodes[0]
		if n.Connected || n.Ready {
			t.Errorf("the node is connected %v and ready %v, want neither", n.Connected, n.Ready)
		}
	})

	t.Run("a word for each task", func(t *testing.T) {
		r := newFactRig(t)
		type task = dockertest.FakeServiceTask
		fact := func(image string, state rollout.TaskState, wanted, started bool) rollout.TaskFact {
			return rollout.TaskFact{
				NodeID: "node-1", Image: image, State: state, WantedRunning: wanted,
				Running: state == rollout.TaskRunning, Started: started,
			}
		}
		// next is the task that waits for the delay of its restart, after one that ended.
		next := task{State: "ready", Desired: "ready"}
		over := func(state, text, container string) task {
			return task{State: state, Desired: "shutdown", Err: text, ContainerID: container}
		}
		for name, c := range map[string]struct {
			tasks []task // newest first
			want  []rollout.TaskFact
		}{
			"the image is pulled": {[]task{{State: "preparing"}}, []rollout.TaskFact{fact(factImage, rollout.TaskStarting, true, false)}},
			"the health check is under way": {
				[]task{{State: "starting", ContainerID: "c1"}}, []rollout.TaskFact{fact(factImage, rollout.TaskStarting, true, false)},
			},
			"it runs": {[]task{{State: "running", ContainerID: "c1"}}, []rollout.TaskFact{fact(factImage, rollout.TaskRunning, true, true)}},
			// The three texts are what Engines 28 and 29 recorded for an image that is not there.
			"the engine has no such image": {
				[]task{next, over("rejected", "No such image: ghcr.io/x/y:1.2.3", "")},
				[]rollout.TaskFact{fact(factImage, rollout.TaskPullFailed, true, false)},
			},
			"the reference cannot be resolved": {
				[]task{next, over("rejected", `failed to resolve reference "127.0.0.1:1/nope:1": failed to do request`, "")},
				[]rollout.TaskFact{fact(factImage, rollout.TaskPullFailed, true, false)},
			},
			"the image is for another platform": {
				[]task{over("rejected", "no match for platform in manifest: not found", "")},
				[]rollout.TaskFact{fact(factImage, rollout.TaskPullFailed, false, false)},
			},
			"the node refuses for another reason": {
				[]task{next, over("rejected", "invalid mount config for type \"bind\"", "")},
				[]rollout.TaskFact{fact(factImage, rollout.TaskExited, true, false)},
			},
			"it ended at once": {
				[]task{next, over("failed", "task: non-zero exit (1)", "c1")},
				[]rollout.TaskFact{fact(factImage, rollout.TaskExited, true, true)},
			},
			"the health check never passed": {
				[]task{next, over("failed", "task: non-zero exit (137): dockerexec: unhealthy container", "c1")},
				[]rollout.TaskFact{fact(factImage, rollout.TaskNeverHealthy, true, true)},
			},
			// What the engine stops for its health and exits well leaves no error at all.
			"the health check stopped it and it exited well": {
				[]task{next, over("complete", "", "c1")},
				[]rollout.TaskFact{fact(factImage, rollout.TaskNeverHealthy, true, true)},
			},
			"the newest failure counts": {
				[]task{over("failed", "task: non-zero exit (1)", "c2"), over("rejected", "No such image: x", "")},
				[]rollout.TaskFact{fact(factImage, rollout.TaskExited, false, true)},
			},
			"it runs after a restart": {
				[]task{{State: "running", ContainerID: "c2"}, over("failed", "task: non-zero exit (1)", "c1")},
				[]rollout.TaskFact{fact(factImage, rollout.TaskRunning, true, true)},
			},
			"swarm went back from it": {
				[]task{{State: "running", ContainerID: "c2", Image: olderImage}, over("failed", "task: non-zero exit (1)", "c1")},
				[]rollout.TaskFact{fact(olderImage, rollout.TaskRunning, true, true), fact(factImage, rollout.TaskExited, false, true)},
			},
			"a task that swarm took away says nothing": {
				[]task{{State: "running", ContainerID: "c2"}, {State: "shutdown", Desired: "shutdown", Image: olderImage}},
				[]rollout.TaskFact{fact(factImage, rollout.TaskRunning, true, true)},
			},
		} {
			t.Run(name, func(t *testing.T) {
				r.fake.SetServiceTasks(ingress.ServiceName, c.tasks...)
				slices.SortFunc(c.want, func(a, b rollout.TaskFact) int { return cmp.Compare(a.Image, b.Image) })
				wantFacts(t, "the tasks", readFacts(t, r.rig, rollout.KindProxy).Tasks, c.want)
			})
		}
	})

	t.Run("the update's state", func(t *testing.T) {
		r := newFactRig(t)
		for state, want := range map[string]rollout.UpdateState{
			"": rollout.UpdateNone, "updating": rollout.UpdateUpdating, "paused": rollout.UpdatePaused,
			"rollback_paused": rollout.UpdatePaused, "completed": rollout.UpdateCompleted,
			"rollback_started": rollout.UpdateRollingBack, "rollback_completed": rollout.UpdateRolledBack,
			"something_new": rollout.UpdateUnknown,
		} {
			r.fake.SetUpdateState(ingress.ServiceName, state, "engine text")
			if got := readFacts(t, r.rig, rollout.KindProxy).Update; got != want {
				t.Errorf("state %q is told as %q, want %q", state, got, want)
			}
		}
	})

	t.Run("the status of an earlier write", func(t *testing.T) {
		r := newFactRig(t)
		old := dockertest.FakeServiceTask{Node: "node-2", State: "running", Image: olderImage}
		now := dockertest.FakeServiceTask{Node: "node-1", State: "running"}
		bad := dockertest.FakeServiceTask{Node: "node-1", State: "failed", Desired: "shutdown", Err: "task: non-zero exit (1)"}
		kept := dockertest.FakeServiceTask{Node: "node-1", State: "running", Image: olderImage}
		for name, c := range map[string]struct {
			state string
			tasks []dockertest.FakeServiceTask
			want  rollout.UpdateState
		}{
			"completed with a task still on the old image":   {"completed", []dockertest.FakeServiceTask{now, old}, rollout.UpdateNone},
			"rolled back with a task still on another image": {"rollback_completed", []dockertest.FakeServiceTask{now, old}, rollout.UpdateNone},
			"paused before any task of the image":            {"paused", []dockertest.FakeServiceTask{kept, old}, rollout.UpdateNone},
			"paused at a task of the image":                  {"paused", []dockertest.FakeServiceTask{bad, old}, rollout.UpdatePaused},
			"completed with every task on the image":         {"completed", []dockertest.FakeServiceTask{now}, rollout.UpdateCompleted},
		} {
			t.Run(name, func(t *testing.T) {
				r.fake.SetServiceTasks(ingress.ServiceName, c.tasks...)
				r.fake.SetUpdateState(ingress.ServiceName, c.state, "engine text")
				if got := readFacts(t, r.rig, rollout.KindProxy).Update; got != c.want {
					t.Errorf("the update = %q, want %q", got, c.want)
				}
			})
		}
	})

	t.Run("nodes that are down, drained or paused", func(t *testing.T) {
		r := newFactRig(t,
			dockertest.FakeNode{ID: "node-1", Hostname: "manager-1", Role: "manager", Leader: true},
			dockertest.FakeNode{ID: "node-2", Hostname: "worker-1", Availability: "drain"},
			dockertest.FakeNode{ID: "node-3", Hostname: "worker-2", Availability: "pause"},
			dockertest.FakeNode{ID: "node-4", Hostname: "worker-3", State: "down"},
		)
		r.nodes.rows = append(r.nodes.rows, factNode("proxy-2", "node-2", "worker-1", "v1.2.2"))
		r.fake.SetServiceTasks(ingress.ServiceName,
			dockertest.FakeServiceTask{Node: "node-1", State: "running"},
			dockertest.FakeServiceTask{Node: "node-3", State: "running", Image: olderImage},
			dockertest.FakeServiceTask{Node: "node-4", State: "running", Image: olderImage},
		)
		r.fake.SetUpdateState(ingress.ServiceName, "completed", "")
		f := readFacts(t, r.rig, rollout.KindProxy)
		wantFacts(t, "the tasks", f.Tasks, []rollout.TaskFact{runsFact("node-1", factImage)})
		if f.Update != rollout.UpdateCompleted {
			t.Errorf("the update = %q, want completed: what a node that is away runs is not counted", f.Update)
		}
		wantFacts(t, "the nodes", f.Nodes, []rollout.NodeFact{
			{ID: "proxy-1", SwarmNodeID: "node-1", Name: "manager-1", Connected: true, Version: "v1.2.3", Ready: true, LastSeen: factSeen},
			{ID: "proxy-2", SwarmNodeID: "node-2", Name: "worker-1", Connected: true, Version: "v1.2.2", Ready: true, LastSeen: factSeen, Away: true},
			{SwarmNodeID: "node-3", Name: "worker-2", Away: true},
			{SwarmNodeID: "node-4", Name: "worker-3", Away: true},
		})
	})

	t.Run("keepalived", func(t *testing.T) {
		nodes := &factNodes{rows: []ingresshub.Node{factNode("proxy-1", "node-1", "manager-1", "v1.2.3")}}
		v := newVIPEnableRig(t, nil, factDeps(nodes))
		wantFacts(t, "a swarm without a virtual IP", readFacts(t, v.rig, rollout.KindKeepalived).Name, "")
		wantVIPAllDone(t, v.enableVIP(ingressdeploy.VIPRequest{Address: vipTestAddress}))
		d, _, err := v.cli.ServiceInspect(testsupport.Context(t), ingress.ServiceNameKeepalived)
		if err != nil {
			t.Fatalf("ServiceInspect: %v", err)
		}
		f := readFacts(t, v.rig, rollout.KindKeepalived)
		wantFacts(t, "the facts", f, rollout.ServiceFacts{
			ID: d.ID, Name: ingress.ServiceNameKeepalived, Version: d.Version, Image: d.Image, Update: rollout.UpdateNone,
			Tasks: []rollout.TaskFact{runsFact("node-1", d.Image), runsFact("node-2", d.Image), runsFact("node-3", d.Image)},
			Nodes: []rollout.NodeFact{
				{ID: "proxy-1", SwarmNodeID: "node-1", Name: "manager-1", Connected: true, Version: "v1.2.3", Ready: true, LastSeen: factSeen},
			},
		})
		if d.Image == "" {
			t.Fatal("the keepalived service names no image")
		}
	})

	t.Run("no service", func(t *testing.T) {
		r := newFactRig(t)
		live := r.liveSpec()
		live.Labels = nil
		if !r.fake.ReplaceServiceSpec(ingress.ServiceName, live) {
			t.Fatal("could not change the live service")
		}
		for _, what := range []string{"a service of the name that is not TierPlan's", "none at all"} {
			f := readFacts(t, r.rig, rollout.KindProxy)
			wantFacts(t, what, []any{f.ID, f.Name, f.Image, f.Update, len(f.Tasks), len(f.Nodes)},
				[]any{"", "", "", rollout.UpdateNone, 0, 1})
			if _, ok := r.service(); ok {
				r.removeService()
			}
		}
	})

	t.Run("a standalone host", func(t *testing.T) {
		nodes := &factNodes{rows: []ingresshub.Node{factNode("proxy-1", "", "host-1", "v1.2.3")}}
		r := newStandaloneRig(t, standaloneRigOptions{deps: factDeps(nodes)})
		tagged := ingressdeploy.ImageRepository + ":1.2.3"
		wantFacts(t, "a host without a proxy", readFacts(t, r.rig, rollout.KindProxy).Name, "")

		r.sys.setHost(hostFixture{Proxy: &proxyFixture{Image: tagged, Created: factImage, Health: "healthy"}})
		want := rollout.ServiceFacts{
			ID: "proxy-1", Name: "tierplan-ingress-proxy-1", Image: tagged, Digest: factDigest, Update: rollout.UpdateNone,
			Tasks: []rollout.TaskFact{runsFact(testAgentID, tagged)},
			Nodes: []rollout.NodeFact{
				{ID: "proxy-1", SwarmNodeID: testAgentID, Name: "host-1", Connected: true, Version: "v1.2.3", Ready: true, LastSeen: factSeen},
			},
		}
		wantFacts(t, "the facts", readFacts(t, r.rig, rollout.KindProxy), want)

		for _, c := range []struct {
			state, health string
			want          rollout.TaskState
		}{
			{"running", "", rollout.TaskRunning},
			{"running", "starting", rollout.TaskStarting},
			{"running", "unhealthy", rollout.TaskNeverHealthy},
			{"restarting", "", rollout.TaskExited},
			{"exited", "", rollout.TaskExited},
			{"created", "", rollout.TaskStarting},
		} {
			r.sys.setHost(hostFixture{Proxy: &proxyFixture{Image: tagged, State: c.state, Health: c.health}})
			wantFacts(t, fmt.Sprintf("%s %s", c.state, c.health), readFacts(t, r.rig, rollout.KindProxy).Tasks, []rollout.TaskFact{{
				NodeID: testAgentID, Image: tagged, State: c.want, WantedRunning: true, Running: c.want == rollout.TaskRunning,
				Started: c.state != "created",
			}})
		}
		wantFacts(t, "keepalived of a standalone host", readFacts(t, r.rig, rollout.KindKeepalived).Name, "")
	})

	t.Run("a read that fails", func(t *testing.T) {
		r := newFactRig(t)
		const secret = "registry-password-in-an-engine-text"
		for name, c := range map[string]struct {
			err  error
			want error
		}{
			"no manager is connected":  {envs.ErrNoManager, rollout.ErrUnreachable},
			"the engine does not say":  {fmt.Errorf("%s: %w", secret, context.DeadlineExceeded), rollout.ErrUnreachable},
			"the agent's policy":       {fmt.Errorf("agent_policy_denied %s: %w", secret, cerrdefs.ErrPermissionDenied), rollout.ErrNotAllowed},
			"the engine wants a login": {fmt.Errorf("%s: %w", secret, cerrdefs.ErrUnauthenticated), rollout.ErrNotAllowed},
		} {
			r.engine.err = c.err
			_, err := r.svc.RolloutFacts(testsupport.Context(t), r.envID, rollout.KindProxy)
			if !errors.Is(err, c.want) || strings.Contains(fmt.Sprint(err), secret) {
				t.Errorf("%s: err = %v, want %v without the engine's words", name, err, c.want)
			}
		}
		ctx, cancel := context.WithCancel(testsupport.Context(t))
		cancel()
		if _, err := r.svc.RolloutFacts(ctx, r.envID, rollout.KindProxy); !errors.Is(err, context.Canceled) {
			t.Errorf("a caller that gave up: err = %v, want its own", err)
		}
		if _, err := r.svc.RolloutFacts(testsupport.Context(t), r.envID, rollout.KindAgent); err == nil {
			t.Error("the facts of an agent were answered")
		}

		s := newStandaloneRig(t, standaloneRigOptions{})
		s.envs.set(func(i *ingressdeploy.EnvInfo) { i.Nodes[0].Connected = false })
		if _, err := s.svc.RolloutFacts(testsupport.Context(t), s.envID, rollout.KindProxy); !errors.Is(err, rollout.ErrUnreachable) {
			t.Errorf("a host that is not connected: err = %v, want unreachable", err)
		}
	})
}
