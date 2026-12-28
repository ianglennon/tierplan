// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

const (
	// managerID and workerID are the swarm node IDs of the two nodes of the recordings.
	managerID = "gxi0n6rfp7cfif5ng6jt9efqa"
	workerID  = "t3kd346h4klqg4fnqgi3cfj84"
	// configuredDataDir is the data directory every recorded container was started with.
	configuredDataDir = "/data"
)

// install is one install to judge: a recorded document, which a test may change, on an engine.
type install struct {
	doc    container.InspectResponse
	engine dockertest.FakeConfig
	// selfID and socketSuffix change what the server knows of itself.
	selfID, socketSuffix string
	// asks is that the names of the data mounts do not settle which container the engine answered with.
	asks bool
	// otherUser is that the server runs as another user than its image's.
	otherUser bool
}

// goodInstall is the recorded install of testdata/name in its good form: the engine has its volumes, and for a swarm
// service on a manager also the service, with one replica pinned to the manager, and the two nodes.
func goodInstall(t *testing.T, name string) *install {
	t.Helper()
	doc := recorded(t, name)
	in := &install{doc: doc, engine: manager(), selfID: doc.ID}
	if name == "swarm-worker.json" {
		in.engine = worker()
	}
	for _, m := range doc.Mounts {
		if m.Name != "" {
			in.engine.Volumes = append(in.engine.Volumes, dockertest.FakeVolume{Name: m.Name, Driver: "local"})
		}
	}
	if id := doc.Config.Labels["com.docker.swarm.service.id"]; id != "" && in.engine.SwarmControl {
		in.engine.ServiceRows = []dockertest.FakeService{{
			ID: id, Name: doc.Config.Labels["com.docker.swarm.service.name"], Replicas: 1, Desired: 1,
			Constraints: []string{"node.hostname == node-1"},
		}}
		in.engine.NodeRows = []dockertest.FakeNode{
			{ID: managerID, Hostname: "node-1", Role: "manager"},
			{ID: workerID, Hostname: "node-2", Role: "worker"},
		}
	}
	return in
}

// read asks for the install, and returns the fake engine that was asked.
func (in *install) read(t *testing.T) (Install, *dockertest.Fake) {
	t.Helper()
	fake := engineWith(t, in.doc, in.engine)
	s := New(Options{
		SocketPath: fake.SocketPath() + in.socketSuffix, SelfID: in.selfID, DataDir: configuredDataDir, OtherUser: in.otherUser,
		Log: slog.New(slog.DiscardHandler), Timeout: time.Minute,
	})
	return s.Install(testsupport.Context(t)), fake
}

// The changes a test makes to an install.

func withoutDataMount(in *install) {
	in.doc.Mounts = slices.DeleteFunc(in.doc.Mounts, func(m container.MountPoint) bool { return m.Destination == configuredDataDir })
}

func onTmpfs(in *install) {
	withoutDataMount(in)
	in.doc.HostConfig.Tmpfs = map[string]string{configuredDataDir: ""}
}

func anonymousData(in *install) {
	for i := range in.engine.Volumes {
		in.engine.Volumes[i].Labels = map[string]string{"com.docker.volume.anonymous": ""}
	}
}

func removedOnExit(in *install) { in.doc.HostConfig.AutoRemove = true }

func replicas(mode string, n uint64) func(*install) {
	return func(in *install) {
		s := &in.engine.ServiceRows[0]
		s.Mode, s.Replicas, s.Desired = mode, n, n
	}
}

func unpinned(in *install) { in.engine.ServiceRows[0].Constraints = nil }

// failing makes the engine fail every read of a path that starts with prefix.
func failing(prefix string) func(*install) {
	return func(in *install) {
		in.engine.FailRead = func(path string) string {
			if strings.HasPrefix(path, prefix) {
				return "the daemon is unwell"
			}
			return ""
		}
	}
}

func changed(changes ...func(*install)) func(*install) {
	return func(in *install) {
		for _, change := range changes {
			change(in)
		}
	}
}

// asksSwarm reports whether the service or the node list was asked for.
func asksSwarm(fake *dockertest.Fake) bool {
	return slices.ContainsFunc(fake.RequestLines(), func(l string) bool {
		return strings.HasPrefix(l, "GET /services") || strings.HasPrefix(l, "GET /nodes")
	})
}

// The verdict of an install, with every reason that applies in the order of CapabilityCodes (D-07, D-08). A read that
// fails never makes an install look capable: without a reason it is unknown, with one it is no and partial (D-06).
func TestCapability(t *testing.T) {
	want := []CapabilityCode{
		"unmanaged", "swarm_worker", "swarm_replicas", "swarm_not_pinned", "other_user", "auto_remove",
		"data_not_mounted", "data_tmpfs", "data_anonymous",
	}
	if !slices.Equal(CapabilityCodes, want) {
		t.Fatalf("CapabilityCodes = %q, want %q", CapabilityCodes, want)
	}

	// socket stands for the path of the fake's socket, which a test cannot name before it has one.
	const socket = "SOCKET"
	yes := Capability{Verdict: Yes, Reasons: []CapabilityReason{}}
	no := func(reasons ...CapabilityReason) Capability { return Capability{Verdict: No, Reasons: reasons} }
	partly := func(reasons ...CapabilityReason) Capability {
		c := Capability{Verdict: No, Reasons: reasons, Partial: true}
		if len(reasons) == 0 {
			c.Verdict, c.Reasons = Unknown, []CapabilityReason{}
		}
		return c
	}
	var (
		worker2   = CapabilityReason{Code: CodeSwarmWorker, Node: "node-2"}
		oneWriter = CapabilityReason{Code: CodeSwarmReplicas}
		notPinned = CapabilityReason{Code: CodeSwarmNotPinned, Node: "node-1"}
		otherUser = CapabilityReason{Code: CodeOtherUser}
		rm        = CapabilityReason{Code: CodeAutoRemove, Dir: configuredDataDir}
		noMount   = CapabilityReason{Code: CodeDataNotMounted, Dir: configuredDataDir}
		tmpfs     = CapabilityReason{Code: CodeDataTmpfs, Dir: configuredDataDir}
		anonymous = CapabilityReason{Code: CodeDataAnonymous, Dir: configuredDataDir}
	)

	// only collects the codes that have a case in which they are the only reason.
	only := map[CapabilityCode]bool{}
	for _, tc := range []struct {
		name, base string
		change     func(*install)
		want       Capability
		// noSwarm is true when neither the service nor the nodes may be asked for.
		noSwarm bool
	}{
		{"docker run", "docker-run.json", nil, yes, true},
		{"compose", "compose.json", nil, yes, true},
		{"a swarm service made by hand", "swarm-service.json", nil, yes, false},
		{"a swarm service of a stack", "swarm-stack.json", nil, yes, false},

		{"the engine does not know the container", "docker-run.json",
			func(in *install) { in.selfID = strings.Repeat("0f", 32) },
			no(CapabilityReason{Code: CodeUnmanaged}), true},
		{"no socket", "docker-run.json", func(in *install) { in.socketSuffix = ".missing" },
			no(CapabilityReason{Code: CodeUnmanaged, Path: socket}), true},
		{"a worker", "swarm-worker.json", nil, no(worker2), true},
		{"no replica", "swarm-service.json", replicas("replicated", 0), no(oneWriter), false},
		{"two replicas", "swarm-service.json", replicas("replicated", 2), no(oneWriter), false},
		{"a global service", "swarm-service.json", replicas("global", 1), no(oneWriter), false},
		{"not pinned", "swarm-service.json", unpinned, no(notPinned), false},
		// The helper runs as the image's user and cannot read what another one wrote (A-IN-02).
		{"--user", "docker-run.json", func(in *install) { in.otherUser = true }, no(otherUser), true},
		{"--rm", "docker-run.json", removedOnExit, no(rm), true},
		{"no mount at the data directory", "docker-run.json", withoutDataMount, no(noMount), true},
		{"--tmpfs", "docker-run.json", onTmpfs, no(tmpfs), true},
		{"a volume in memory", "docker-run.json", func(in *install) {
			in.engine.Volumes[0].Options = map[string]string{"type": "tmpfs", "device": "tmpfs"}
		}, no(tmpfs), true},
		{"an anonymous volume", "compose.json", anonymousData, no(anonymous), true},

		{"a service with everything against it", "swarm-service.json",
			changed(replicas("replicated", 2), unpinned, onTmpfs), no(oneWriter, notPinned, tmpfs), false},
		{"a worker with an anonymous volume", "swarm-worker.json", anonymousData, no(worker2, anonymous), true},
		{"--rm without a mount", "docker-run.json", changed(removedOnExit, withoutDataMount), no(rm, noMount), true},

		{"a service that cannot be read", "swarm-service.json", failing("/services/"), partly(), false},
		{"a service that is not there", "swarm-service.json",
			func(in *install) { in.engine.ServiceRows = nil }, partly(), false},
		{"a node list that cannot be read", "swarm-stack.json", failing("/nodes"), partly(), false},
		{"a service that cannot be read, on tmpfs", "swarm-service.json",
			changed(failing("/services/"), onTmpfs), partly(tmpfs), false},
		{"a service that cannot be read, with --rm", "swarm-service.json",
			changed(failing("/services/"), removedOnExit), partly(rm), false},
		{"two replicas and a node list that cannot be read", "swarm-service.json",
			changed(replicas("replicated", 2), failing("/nodes")), partly(oneWriter), false},
		{"a node whose role is unknown", "swarm-stack.json",
			func(in *install) { in.engine.SwarmState, in.engine.SwarmControl = "locked", false }, partly(), true},
		{"a node that could not be read", "swarm-stack.json", func(in *install) { in.engine.FailInfo = true }, partly(), true},
		{"a volume that cannot be read", "docker-run.json", failing("/volumes/"), partly(), true},
		{"a shape that could not be read", "docker-run.json", failing("/containers/"), partly(), true},
	} {
		if tc.want.Verdict == No && !tc.want.Partial && len(tc.want.Reasons) == 1 {
			only[tc.want.Reasons[0].Code] = true
		}
		t.Run(tc.name, func(t *testing.T) {
			in := goodInstall(t, tc.base)
			if tc.change != nil {
				tc.change(in)
			}
			got, fake := in.read(t)

			want := tc.want
			want.Reasons = slices.Clone(want.Reasons)
			for i := range want.Reasons {
				if want.Reasons[i].Path == socket {
					want.Reasons[i].Path = fake.SocketPath() + in.socketSuffix
				}
			}
			if !reflect.DeepEqual(got.Capability, want) {
				t.Errorf("capability of %s = %#v, want %#v", got, got.Capability, want)
			}
			if tc.noSwarm && asksSwarm(fake) {
				t.Errorf("the service or the nodes were asked for: %q", fake.RequestLines())
			}
		})
	}
	for _, code := range CapabilityCodes {
		if !only[code] {
			t.Errorf("no case in which %s is the only reason", code)
		}
	}
}

// A swarm service is pinned when one of its == constraints on the node's ID, host name or labels holds for the server's
// node and for no other, as the swarm itself judges a constraint (D-45).
func TestCapabilityPinned(t *testing.T) {
	var (
		self  = dockertest.FakeNode{ID: managerID, Hostname: "node-1", Role: "manager", Labels: map[string]string{"tierplan": "true"}}
		other = dockertest.FakeNode{ID: workerID, Hostname: "node-2", Role: "worker"}
		also  = dockertest.FakeNode{ID: workerID, Hostname: "node-2", Role: "worker", Labels: map[string]string{"tierplan": "true"}}
		// old and twin are second entries of this node's host name.
		old  = dockertest.FakeNode{ID: "old0000000000000000000000", Hostname: "node-1", State: "down"}
		twin = dockertest.FakeNode{ID: "twin000000000000000000000", Hostname: "node-1"}
		gone = dockertest.FakeNode{ID: workerID, Hostname: "node-2", State: "down", Labels: map[string]string{"tierplan": "true"}}
	)
	two := []dockertest.FakeNode{self, other}
	for _, tc := range []struct {
		name        string
		constraints []string
		nodes       []dockertest.FakeNode
		pinned      bool
	}{
		{"the host name, written by hand", []string{"node.hostname==node-1"}, two, true},
		{"the host name, as a stack writes it", []string{"node.hostname == node-1"}, two, true},
		{"the host name in another case", []string{"Node.Hostname == NODE-1"}, two, true},
		{"the node ID", []string{"node.id == " + managerID}, two, true},
		{"a label one node has", []string{"node.labels.tierplan == true"}, two, true},
		{"a label two nodes have", []string{"node.labels.tierplan == true"}, []dockertest.FakeNode{self, also}, false},
		{"a label this node and a node that is down have", []string{"node.labels.tierplan == true"},
			[]dockertest.FakeNode{self, gone}, false},
		{"one constraint of two pins", []string{"node.role == manager", "node.id == " + managerID}, two, true},
		{"not another node", []string{"node.hostname != node-2"}, two, false},
		{"the role", []string{"node.role == manager"}, two, false},
		{"the name of another node", []string{"node.hostname == node-2"}, two, false},
		{"a constraint that does not parse", []string{"node.hostname=node-1"}, two, false},
		// The swarm goes on with no constraint at all when one does not parse.
		{"a pin beside a constraint that does not parse", []string{"node.hostname == node-1", "nonsense"}, two, false},
		{"no constraint on a swarm of one node", nil, []dockertest.FakeNode{self}, false},
		{"an old entry of this node that is down", []string{"node.hostname == node-1"}, []dockertest.FakeNode{self, other, old}, true},
		{"a second node of the same name", []string{"node.hostname == node-1"}, []dockertest.FakeNode{self, twin}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := goodInstall(t, "swarm-stack.json")
			in.engine.ServiceRows[0].Constraints = tc.constraints
			in.engine.NodeRows = tc.nodes

			got, _ := in.read(t)

			want := Capability{Verdict: Yes, Reasons: []CapabilityReason{}}
			if !tc.pinned {
				want = Capability{Verdict: No, Reasons: []CapabilityReason{{Code: CodeSwarmNotPinned, Node: "node-1"}}}
			}
			if !reflect.DeepEqual(got.Capability, want) {
				t.Errorf("capability = %#v, want %#v", got.Capability, want)
			}
		})
	}

	t.Run("a node list that cannot be read", func(t *testing.T) {
		in := goodInstall(t, "swarm-stack.json")
		failing("/nodes")(in)
		got, _ := in.read(t)
		if want := (Capability{Verdict: Unknown, Reasons: []CapabilityReason{}, Partial: true}); !reflect.DeepEqual(got.Capability, want) {
			t.Errorf("capability = %#v, want %#v", got.Capability, want)
		}
	})
}
