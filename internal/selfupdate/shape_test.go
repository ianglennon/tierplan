// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// canary starts every value of an environment variable in the recorded documents.
const canary = "canary-51"

// recordedImage is the image reference every recorded container was started from.
const recordedImage = "ghcr.io/ianglennon/tierplan:0.4"

// The five installs recorded in testdata, one inspect document each.
var recordings = []string{"docker-run.json", "compose.json", "swarm-service.json", "swarm-stack.json", "swarm-worker.json"}

// recorded is the inspect document of testdata/name.
func recorded(t *testing.T, name string) container.InspectResponse {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name)) //nolint:gosec // G304: a recording of this package, by a name the tests choose
	if err != nil {
		t.Fatal(err)
	}
	var doc container.InspectResponse
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("testdata/%s: %v", name, err)
	}
	return doc
}

// engineWith is a fake engine whose one container answers its inspect with doc.
func engineWith(t *testing.T, doc container.InspectResponse, cfg dockertest.FakeConfig) *dockertest.Fake {
	t.Helper()
	cfg.Containers = []dockertest.FakeContainer{{
		ID: doc.ID, Names: []string{doc.Name}, Image: doc.Config.Image, State: "running",
		Inspect: dockertest.FakeInspect{Document: &doc},
	}}
	return dockertest.NewFake(t, cfg)
}

// reader is a Service on the fake's socket for the container of doc. Its timeout is long, so that no test depends on
// how fast the machine is.
func reader(fake *dockertest.Fake, doc container.InspectResponse, log *slog.Logger) *Service {
	return New(Options{SocketPath: fake.SocketPath(), SelfID: doc.ID, Log: log, Timeout: time.Minute})
}

// asked counts the requests the fake served whose path ends in suffix.
func asked(fake *dockertest.Fake, suffix string) int {
	n := 0
	for _, p := range fake.Requests() {
		if strings.HasSuffix(p, suffix) {
			n++
		}
	}
	return n
}

// manager and worker are the two nodes the recordings were made on, as /info answers there.
func manager() dockertest.FakeConfig {
	return dockertest.FakeConfig{Hostname: "node-1", SwarmState: "active", SwarmControl: true, SwarmNodeID: "gxi0n6rfp7cfif5ng6jt9efqa"}
}

func worker() dockertest.FakeConfig {
	return dockertest.FakeConfig{Hostname: "node-2", SwarmState: "active", SwarmNodeID: "t3kd346h4klqg4fnqgi3cfj84"}
}

// Each recorded install is read as what it is, with the names an admin knows it by. The plain container and the
// compose project are on a swarm manager too, as they were recorded: that gives them no node.
func TestShape(t *testing.T) {
	const composeDir = "/root/tp51-rec compose"
	type kept struct{ serviceID, configFiles string }
	cases := map[string]struct {
		engine dockertest.FakeConfig
		want   Install
		kept   kept
	}{
		"docker-run.json": {
			engine: manager(),
			want:   Install{Shape: DockerRun, Container: "tp51-rec-run", Image: recordedImage},
		},
		"compose.json": {
			engine: manager(),
			want: Install{
				Shape: Compose, Project: "tp51-rec-compose", Service: "tierplan", Container: "tp51-rec-compose-tierplan-1",
				ProjectDir: composeDir, Image: recordedImage,
			},
			kept: kept{configFiles: composeDir + "/compose.yaml"},
		},
		"swarm-service.json": {
			engine: manager(),
			want: Install{
				Shape: SwarmService, Service: "tp51-rec-svc", Container: "tp51-rec-svc.1.eaan9ymdgozytjtjbqifemi1b",
				Node: &Node{Name: "node-1", Role: "manager"}, Image: recordedImage,
			},
			kept: kept{serviceID: "gnoqn0s0acmrd5evsxk4wy8j0"},
		},
		"swarm-stack.json": {
			engine: manager(),
			want: Install{
				Shape: SwarmStack, Stack: "tp51-rec-stack", Service: "tp51-rec-stack_tierplan",
				Container: "tp51-rec-stack_tierplan.1.aiv53oayyz9ycf2qm85101oc0",
				Node:      &Node{Name: "node-1", Role: "manager"}, Image: recordedImage,
			},
			kept: kept{serviceID: "r7z0ft0vwzxu7rcdgd2ipggzx"},
		},
		"swarm-worker.json": {
			engine: worker(),
			want: Install{
				Shape: SwarmService, Service: "tp51-rec-worker", Container: "tp51-rec-worker.1.qswkx6vhin5s9mrjapnlxzjhz",
				Node: &Node{Name: "node-2", Role: "worker"}, Image: recordedImage,
			},
			kept: kept{serviceID: "k2hlvm86caok9jgb94rm6h8o7"},
		},
	}
	if len(cases) != len(recordings) {
		t.Fatalf("%d cases for %d recordings", len(cases), len(recordings))
	}
	for _, name := range recordings {
		tc := cases[name]
		t.Run(name, func(t *testing.T) {
			doc := recorded(t, name)
			fake := engineWith(t, doc, tc.engine)
			logs := &bytes.Buffer{}
			log := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

			got := reader(fake, doc, log).Install(testsupport.Context(t))

			want := tc.want
			want.SocketPath = fake.SocketPath()
			plain := got
			plain.doc, plain.serviceID, plain.configFiles = nil, "", ""
			if !reflect.DeepEqual(plain, want) {
				t.Errorf("Install = %#v (node %#v), want %#v (node %#v)", plain, plain.Node, want, want.Node)
			}
			if k := (kept{got.serviceID, got.configFiles}); k != tc.kept {
				t.Errorf("service ID and config files = %+v, want %+v", k, tc.kept)
			}
			infos := 0
			if tc.want.Node != nil {
				infos = 1
			}
			if n := asked(fake, "/info"); n != infos {
				t.Errorf("/info was asked %d times, want %d", n, infos)
			}

			// The document is kept for later reads, with the values in it, and printing or logging the install shows
			// none of them.
			if got.doc == nil || got.doc.Config == nil ||
				!slices.Contains(got.doc.Config.Env, "TIERPLAN_ENCRYPTION_KEY="+canary+"-key") {
				t.Fatal("the install does not keep the inspect document it was read from")
			}
			printed := fmt.Sprintf("%v %+v %+v", got, got, &got)
			log.Debug("the install", "install", got, "pointer", &got)
			slog.New(slog.NewTextHandler(logs, nil)).Info("the install", "install", got)
			if strings.Contains(printed, canary) || strings.Contains(logs.String(), canary) {
				t.Errorf("a value of a variable is in what was printed or logged:\n%s\n%s", printed, logs)
			}
			if !strings.Contains(printed, string(tc.want.Shape)) || !strings.Contains(logs.String(), string(tc.want.Shape)) {
				t.Errorf("printing and logging the install do not show its shape:\n%s\n%s", printed, logs)
			}
			// Nothing but the shape and the reason: not even the container's name.
			if strings.Contains(printed, "tp51-rec") || strings.Contains(logs.String(), "tp51-rec") {
				t.Errorf("printing or logging the install shows more than its shape:\n%s\n%s", printed, logs)
			}
		})
	}
}

// Swarm labels win over compose labels, and only the labels that name a swarm service or a compose project count
// (D-02).
func TestShapeLabels(t *testing.T) {
	const (
		serviceName = "com.docker.swarm.service.name"
		serviceID   = "com.docker.swarm.service.id"
		namespace   = "com.docker.stack.namespace"
		project     = "com.docker.compose.project"
		service     = "com.docker.compose.service"
	)
	for _, tc := range []struct {
		name   string
		labels map[string]string
		want   Install
	}{
		{"swarm over compose", map[string]string{serviceName: "shop_web", namespace: "shop", project: "other", service: "x"},
			Install{Shape: SwarmStack, Stack: "shop", Service: "shop_web"}},
		{"a service without a stack", map[string]string{serviceName: "web", serviceID: "s1"},
			Install{Shape: SwarmService, Service: "web"}},
		{"a service with a stack", map[string]string{serviceName: "shop_web", serviceID: "s1", namespace: "shop"},
			Install{Shape: SwarmStack, Stack: "shop", Service: "shop_web"}},
		{"the service ID alone", map[string]string{serviceID: "s1"}, Install{Shape: SwarmService}},
		{"a compose project", map[string]string{project: "shop", service: "web"},
			Install{Shape: Compose, Project: "shop", Service: "web"}},
		{"a compose service label without a project", map[string]string{service: "web"}, Install{Shape: DockerRun}},
		{"a stack label without a service", map[string]string{namespace: "shop"}, Install{Shape: DockerRun}},
		{"other swarm and compose labels", map[string]string{"com.docker.swarm.node.id": "n1", "com.docker.compose.version": "5"},
			Install{Shape: DockerRun}},
		{"empty values", map[string]string{serviceName: "", serviceID: "", project: ""}, Install{Shape: DockerRun}},
		{"no labels", nil, Install{Shape: DockerRun}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := shapeOf(container.InspectResponse{Name: "/c", Config: &container.Config{Labels: tc.labels}})
			if err != nil {
				t.Fatal(err)
			}
			want := tc.want
			want.Container = "c"
			got.doc, got.serviceID, got.configFiles = nil, "", ""
			if !reflect.DeepEqual(got, want) {
				t.Errorf("shapeOf = %#v, want %#v", got, want)
			}
		})
	}
}

// A node that is not an active member of its swarm has an unknown role: a locked manager says it controls nothing, and
// is no worker.
func TestShapeSwarmState(t *testing.T) {
	doc := recorded(t, "swarm-stack.json")
	for _, tc := range []struct {
		state   string
		control bool
		role    string
	}{
		{"active", true, "manager"},
		{"active", false, "worker"},
		{"locked", false, "unknown"},
		{"pending", false, "unknown"},
		{"error", true, "unknown"},
		{"inactive", false, "unknown"},
	} {
		t.Run(fmt.Sprintf("%s control %t", tc.state, tc.control), func(t *testing.T) {
			fake := engineWith(t, doc, dockertest.FakeConfig{Hostname: "node-1", SwarmState: tc.state, SwarmControl: tc.control})
			got := reader(fake, doc, slog.New(slog.DiscardHandler)).Install(testsupport.Context(t))
			if got.Shape != SwarmStack || got.Node == nil || *got.Node != (Node{Name: "node-1", Role: tc.role}) {
				t.Errorf("shape %q, node %+v, want swarm_stack on node-1 with the role %s", got.Shape, got.Node, tc.role)
			}
		})
	}

	t.Run("a failing /info", func(t *testing.T) {
		fake := engineWith(t, doc, dockertest.FakeConfig{Hostname: "node-1", SwarmState: "active", SwarmControl: true, FailInfo: true})
		logs := &bytes.Buffer{}
		got := reader(fake, doc, slog.New(slog.NewJSONHandler(logs, nil))).Install(testsupport.Context(t))
		if got.Shape != SwarmStack || got.Reason != "" || got.Stack != "tp51-rec-stack" || got.Node != nil {
			t.Errorf("shape %q, reason %q, stack %q, node %+v, want the stack without a node", got.Shape, got.Reason, got.Stack, got.Node)
		}
		if !strings.Contains(logs.String(), `"level":"WARN"`) || !strings.Contains(logs.String(), "info is down") {
			t.Errorf("the failed read of /info is not logged: %s", logs)
		}
	})
}

// Two reads with nothing changed on the host give the same answer.
func TestShapeTwice(t *testing.T) {
	for _, name := range recordings {
		t.Run(name, func(t *testing.T) {
			doc := recorded(t, name)
			cfg := manager()
			if name == "swarm-worker.json" {
				cfg = worker()
			}
			s := reader(engineWith(t, doc, cfg), doc, slog.New(slog.DiscardHandler))
			first := s.Install(testsupport.Context(t))
			second := s.Install(testsupport.Context(t))
			if first.Shape == Unreadable {
				t.Fatalf("the read failed: %s", first.Reason)
			}
			if !reflect.DeepEqual(first, second) {
				t.Errorf("the second read differs: %#v (node %+v), then %#v (node %+v)", first, first.Node, second, second.Node)
			}
		})
	}
}

// Ten reads at once give the same answer, and one whose request is cancelled ends its engine calls and leaves the
// others alone. The engine holds every ping until the test lets go, so each read is under way when it is cancelled.
func TestShapeAtOnce(t *testing.T) {
	const reads = 10
	doc := recorded(t, "swarm-stack.json")
	hold := make(chan struct{})
	cfg := manager()
	cfg.ProbeHold = hold
	fake := engineWith(t, doc, cfg)
	s := reader(fake, doc, slog.New(slog.DiscardHandler))

	ctx, cancel := context.WithCancel(testsupport.Context(t))
	defer cancel()
	cancelled := make(chan Install, 1)
	go func() { cancelled <- s.Install(ctx) }()
	answers := make(chan Install, reads)
	for range reads {
		go func() { answers <- s.Install(testsupport.Context(t)) }()
	}
	if err := fake.Await(testsupport.Context(t), func() bool { return asked(fake, "/_ping") >= reads+1 }); err != nil {
		t.Fatalf("waiting for every read to reach the engine: %v", err)
	}

	cancel()
	if got := testsupport.Await(t, "the cancelled read to return while the engine holds its ping", cancelled); got.Shape != Unreadable {
		t.Errorf("the cancelled read answered %q, want unreadable", got.Shape)
	}
	if len(answers) != 0 {
		t.Errorf("%d other reads returned while the engine holds their ping", len(answers))
	}

	close(hold)
	want := testsupport.Await(t, "a read", answers)
	if want.Shape != SwarmStack || want.Stack != "tp51-rec-stack" || want.Node == nil || want.Node.Role != "manager" {
		t.Fatalf("a read answered %#v (node %+v), want the stack on a manager", want, want.Node)
	}
	for range reads - 1 {
		if got := testsupport.Await(t, "a read", answers); !reflect.DeepEqual(got, want) {
			t.Errorf("two reads differ: %#v (node %+v) and %#v (node %+v)", got, got.Node, want, want.Node)
		}
	}
	// The cancelled read asked for its ping and nothing after it.
	if n := asked(fake, "/json"); n != reads {
		t.Errorf("%d inspects were asked, want %d: one for each read that was not cancelled", n, reads)
	}
}
