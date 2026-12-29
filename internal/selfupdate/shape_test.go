// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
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

// engineWith is a fake engine whose first container answers its inspect with doc, followed by those of cfg.
func engineWith(t *testing.T, doc container.InspectResponse, cfg dockertest.FakeConfig) *dockertest.Fake {
	t.Helper()
	return engineWithFiles(t, doc, cfg, nil)
}

// engineWithFiles is engineWith for a container that has files.
func engineWithFiles(t *testing.T, doc container.InspectResponse, cfg dockertest.FakeConfig, files map[string]dockertest.FakeFile) *dockertest.Fake {
	t.Helper()
	cfg.Containers = append([]dockertest.FakeContainer{{
		ID: doc.ID, Names: []string{doc.Name}, Image: doc.Config.Image, State: "running",
		Inspect: dockertest.FakeInspect{Document: &doc, Files: files},
	}}, cfg.Containers...)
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
			plain.doc, plain.raw, plain.serviceID, plain.taskID, plain.configFiles = nil, nil, "", "", ""
			// TestCapability is about the verdict, TestNoCommand about the steps and the tests of FileImage about what
			// the file named, which only these two shapes have.
			plain.Capability, plain.NoCommand, plain.data = Capability{}, "", dataMount{}
			if (plain.FileImage != nil) != (tc.want.Shape == Compose || tc.want.Shape == SwarmStack) {
				t.Errorf("file = %+v of a %s", plain.FileImage, tc.want.Shape)
			}
			plain.FileImage = nil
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
			// The engine's own text too, which the manual command is read from.
			if !bytes.Contains(got.raw, []byte(`"HostConfig"`)) {
				t.Error("the install does not keep the engine's answer")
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
		number      = "com.docker.compose.container-number"
		hash        = "com.docker.compose.config-hash"
		oneoff      = "com.docker.compose.oneoff"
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
		{"a compose project", map[string]string{project: "shop", service: "web", number: "1", hash: "abc", oneoff: "False"},
			Install{Shape: Compose, Project: "shop", Service: "web"}},
		{"a compose container with its number alone", map[string]string{project: "shop", service: "web", number: "1"},
			Install{Shape: Compose, Project: "shop", Service: "web"}},
		{"a compose container with its config hash alone", map[string]string{project: "shop", service: "web", hash: "abc"},
			Install{Shape: Compose, Project: "shop", Service: "web"}},
		// An image that compose built carries the project and the service, and so does every container of it.
		{"docker run of an image that compose built", map[string]string{project: "shop", service: "web"},
			Install{Shape: DockerRun}},
		// docker compose run makes a container that compose up does not replace.
		{"a one-off of docker compose run", map[string]string{project: "shop", service: "web", number: "1", hash: "abc", oneoff: "True"},
			Install{Shape: DockerRun}},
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

// socketIn is a unix socket path in a directory of its own, short enough for any TMPDIR, and a listener on it.
func socketIn(t *testing.T) (string, *net.UnixListener) {
	t.Helper()
	dir, err := os.MkdirTemp("", "tpsu")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "d.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	return path, ln
}

// engineThat is a socket whose engine does with each connection what handle says: it never answers one that handle
// keeps open.
func engineThat(t *testing.T, handle func(net.Conn)) string {
	t.Helper()
	path, ln := socketIn(t)
	var (
		mu    sync.Mutex
		conns []net.Conn
		done  = make(chan struct{})
	)
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
			handle(c)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	return path
}

// asRoot skips a test of a permission that root is not held to.
func asRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root is refused by no file mode")
	}
}

// Without a shape there is exactly one reason. Unmanaged says something about the install and needs no engine that
// misbehaves; an engine that is silent, broken or refuses the read is unreadable and never unmanaged (D-03, D-46).
// Another container is never shown as TierPlan's own (D-40).
func TestShapeReasons(t *testing.T) {
	doc := recorded(t, "docker-run.json")
	const dataDir = "/data"
	// ownData is a mountinfo of a server whose data directory is on the volume of that name.
	ownData := func(volume string) string {
		return ownRootFS + ownLine("/var/lib/docker/volumes/"+volume+"/_data", dataDir, "ext4")
	}
	// on is the options of a server in a container whose socket leads to an engine that knows its container.
	on := func(t *testing.T, cfg dockertest.FakeConfig, fake **dockertest.Fake) Options {
		t.Helper()
		cfg.Volumes = []dockertest.FakeVolume{{Name: "tp51-rec-run-data"}}
		*fake = engineWith(t, doc, cfg)
		return Options{SocketPath: (*fake).SocketPath(), SelfID: doc.ID, InContainer: true, DataDir: dataDir}
	}
	plain := func(change func(*Options)) func(*testing.T, **dockertest.Fake) Options {
		return func(t *testing.T, fake **dockertest.Fake) Options {
			t.Helper()
			o := on(t, manager(), fake)
			change(&o)
			return o
		}
	}

	for _, tc := range []struct {
		name    string
		options func(t *testing.T, fake **dockertest.Fake) Options
		shape   Shape
		reason  Reason
		// asked is true when the engine is asked anything at all.
		asked bool
		// logged is the level of the line the outcome is logged with, empty when there is none.
		logged string
	}{
		{"not in a container", plain(func(o *Options) { o.InContainer, o.SelfID = false, "" }),
			Unmanaged, NotInContainer, false, "DEBUG"},
		{"a container ID alone says it is a container", plain(func(o *Options) { o.InContainer = false }),
			DockerRun, "", true, ""},
		{"no socket file", plain(func(o *Options) { o.SocketPath += ".missing" }),
			Unmanaged, NoSocket, false, "DEBUG"},
		{"no socket file and no ID", plain(func(o *Options) { o.SocketPath, o.SelfID = o.SocketPath+".missing", "" }),
			Unmanaged, NoSocket, false, "DEBUG"},
		{"no socket configured", plain(func(o *Options) { o.SocketPath = "" }),
			Unmanaged, NoSocket, false, "DEBUG"},
		{"a file that is no socket", plain(func(o *Options) { o.SocketPath = filepath.Join("testdata", "docker-run.json") }),
			Unmanaged, NoSocket, false, "DEBUG"},
		{"in a container of which no ID is found", plain(func(o *Options) { o.SelfID = "" }),
			Unmanaged, ContainerUnknown, false, "DEBUG"},
		{"the engine does not know the container", plain(func(o *Options) { o.SelfID = strings.Repeat("0f", 32) }),
			Unmanaged, ContainerUnknown, true, "DEBUG"},
		{"the data mount of this process", plain(func(o *Options) { o.MountInfo = ownData("tp51-rec-run-data") }),
			DockerRun, "", true, ""},
		{"the document of another container", plain(func(o *Options) { o.MountInfo = ownData("tierplan-data") }),
			Unmanaged, ContainerUnknown, true, "INFO"},

		{"a socket this user may not open", func(t *testing.T, fake **dockertest.Fake) Options {
			asRoot(t)
			o := on(t, manager(), fake)
			if err := os.Chmod(o.SocketPath, 0); err != nil {
				t.Fatal(err)
			}
			return o
		}, Unreadable, SocketRefused, false, "WARN"},
		{"a socket in a folder this user may not enter", func(t *testing.T, fake **dockertest.Fake) Options {
			asRoot(t)
			o := on(t, manager(), fake)
			dir := filepath.Dir(o.SocketPath)
			if err := os.Chmod(dir, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // G302: the test's own directory, so that it can be removed
			return o
		}, Unreadable, SocketRefused, false, "WARN"},
		{"a proxy that allows no container reads", func(t *testing.T, fake **dockertest.Fake) Options {
			cfg := manager()
			cfg.DenyRead = func(path string) bool { return strings.HasPrefix(path, "/containers/") }
			return on(t, cfg, fake)
		}, Unreadable, SocketRefused, true, "WARN"},
		{"a stopped engine whose socket file is still there", plain(func(o *Options) {
			path, ln := socketIn(t)
			ln.SetUnlinkOnClose(false)
			if err := ln.Close(); err != nil {
				t.Fatal(err)
			}
			o.SocketPath = path
		}), Unreadable, EngineUnreachable, false, "WARN"},
		{"an engine that accepts and never answers", plain(func(o *Options) {
			o.SocketPath, o.Timeout = engineThat(t, func(net.Conn) {}), 100*time.Millisecond
		}), Unreadable, EngineUnreachable, false, "WARN"},
		{"an engine that hangs up", plain(func(o *Options) {
			o.SocketPath = engineThat(t, func(c net.Conn) { _ = c.Close() })
		}), Unreadable, EngineUnreachable, false, "WARN"},
		{"an engine that fails", func(t *testing.T, fake **dockertest.Fake) Options {
			cfg := manager()
			cfg.FailRead = func(path string) string {
				if strings.HasPrefix(path, "/containers/") {
					return "the daemon is unwell"
				}
				return ""
			}
			return on(t, cfg, fake)
		}, Unreadable, ReadFailed, true, "WARN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var fake *dockertest.Fake
			o := tc.options(t, &fake)
			logs := &bytes.Buffer{}
			o.Log = slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			if o.Timeout == 0 {
				o.Timeout = time.Minute
			}

			got := New(o).Install(testsupport.Context(t))

			if got.Shape != tc.shape || got.Reason != tc.reason || got.SocketPath != o.SocketPath {
				t.Errorf("Install = %s on %q, want %s (%s) on %q; log: %s",
					got, got.SocketPath, tc.shape, tc.reason, o.SocketPath, logs)
			}
			if tc.reason != "" && (got.Container != "" || got.Image != "" || got.Node != nil || got.doc != nil) {
				t.Errorf("an install without a shape names a container: %#v", got.Container)
			}
			if asked := fake != nil && len(fake.Requests()) > 0; asked != tc.asked {
				t.Errorf("the engine was asked: %t, want %t", asked, tc.asked)
			}
			if tc.logged == "" {
				if logs.Len() != 0 {
					t.Errorf("logged %s, want nothing", logs)
				}
			} else if !strings.Contains(logs.String(), `"level":"`+tc.logged+`"`) ||
				tc.logged != "WARN" && strings.Contains(logs.String(), `"level":"WARN"`) {
				t.Errorf("logged %s, want a line at %s and no warning for an unmanaged one", logs, tc.logged)
			}
			if strings.Contains(logs.String(), canary) {
				t.Errorf("a value of a variable is in the log: %s", logs)
			}
		})
	}
}
