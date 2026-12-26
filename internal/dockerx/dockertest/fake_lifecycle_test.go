// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockertest_test

import (
	"context"
	"maps"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

const zeroTime = "0001-01-01T00:00:00Z"

func running(id, name string) dockertest.FakeContainer {
	return dockertest.FakeContainer{
		ID: id, Names: []string{"/" + name}, Image: "app:1", State: "running", Status: "Up 1 hour",
		Inspect: dockertest.FakeInspect{StartedAt: "2026-01-02T03:04:05Z"},
	}
}

func lifecycleFake(t *testing.T, cfg dockertest.FakeConfig) (*dockerx.Client, *dockertest.Fake) {
	t.Helper()
	fake := dockertest.NewFake(t, cfg)
	c, err := dockerx.New(fake)
	if err != nil {
		t.Fatalf("dockerx.New: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, fake
}

func inspect(t *testing.T, c *dockerx.Client, ref string) container.InspectResponse {
	t.Helper()
	in, err := c.ContainerInspectFull(testsupport.Context(t), ref)
	if err != nil {
		t.Fatalf("inspect %s: %v", ref, err)
	}
	return in
}

func act(t *testing.T, c *dockerx.Client, ref string, verb dockerx.ContainerVerb) {
	t.Helper()
	if err := c.ContainerAction(testsupport.Context(t), ref, verb, dockerx.ActionOptions{}); err != nil {
		t.Fatalf("%s %s: %v", verb, ref, err)
	}
}

func TestFakeRestartPolicy(t *testing.T) {
	c, fake := lifecycleFake(t, dockertest.FakeConfig{
		Containers:      []dockertest.FakeContainer{running("web-id", "web")},
		RestartPolicies: map[string]string{"web-id": "unless-stopped"},
	})
	ctx := testsupport.Context(t)

	want := container.RestartPolicy{Name: container.RestartPolicyOnFailure, MaximumRetryCount: 3}
	if err := c.ContainerRestartPolicy(ctx, "web-id", want); err != nil {
		t.Fatalf("ContainerRestartPolicy: %v", err)
	}
	if got := fake.Writes(); !slices.Equal(got, []string{"POST /containers/web-id/update"}) {
		t.Errorf("writes = %v, want one update", got)
	}
	updates := fake.ContainerUpdates()
	if len(updates) != 1 || updates[0].ID != "web-id" {
		t.Fatalf("updates = %+v, want one of web-id", updates)
	}
	if updates[0].Config.RestartPolicy != want {
		t.Errorf("policy sent = %+v, want %+v", updates[0].Config.RestartPolicy, want)
	}
	// The engine reads a zero value as "leave as it is".
	if !reflect.DeepEqual(updates[0].Config.Resources, container.Resources{}) {
		t.Errorf("the update carries other settings: %+v", updates[0].Config.Resources)
	}
	if got := inspect(t, c, "web").HostConfig.RestartPolicy; got != want {
		t.Errorf("inspect shows %+v, want %+v", got, want)
	}

	// No policy is sent as "no": the engine takes an empty name as no change.
	if err := c.ContainerRestartPolicy(ctx, "web-id", container.RestartPolicy{}); err != nil {
		t.Fatalf("ContainerRestartPolicy with no policy: %v", err)
	}
	if got := inspect(t, c, "web").HostConfig.RestartPolicy; got.Name != container.RestartPolicyDisabled {
		t.Errorf("inspect shows %+v, want the policy no", got)
	}

	if err := c.ContainerRestartPolicy(ctx, "nope", want); !dockerx.IsNotFound(err) {
		t.Errorf("update of an unknown container = %v, want not found", err)
	}
}

// A create takes each empty setting of its health check from the image, one by one, as Docker 24 and 29 do.
func TestFakeCreatedHealthcheck(t *testing.T) {
	// wall-clock: fields of health checks, which the fake engine stores and never runs.
	image := container.HealthConfig{Test: []string{"CMD", "true"}, Interval: 11 * time.Second, Timeout: 12 * time.Second, Retries: 4}
	c, _ := lifecycleFake(t, dockertest.FakeConfig{Images: []dockertest.FakeImage{{
		ID: "sha256:1111111111111111111111111111111111111111111111111111111111111111", RepoTags: []string{"app:2"}, Healthcheck: &image,
	}}})
	ctx := testsupport.Context(t)
	for name, tc := range map[string]struct{ asked, want *container.HealthConfig }{
		"none asked for": {nil, &image},
		"one setting": {&container.HealthConfig{Interval: time.Second},
			// wall-clock: a field of a health check, which is only compared.
			&container.HealthConfig{Test: []string{"CMD", "true"}, Interval: time.Second, Timeout: 12 * time.Second, Retries: 4}},
		"switched off": {&container.HealthConfig{Test: []string{"NONE"}},
			// wall-clock: a field of a health check, which is only compared.
			&container.HealthConfig{Test: []string{"NONE"}, Interval: 11 * time.Second, Timeout: 12 * time.Second, Retries: 4}},
	} {
		id, _, err := c.ContainerCreate(ctx, strings.ReplaceAll(name, " ", "-"), &container.Config{Image: "app:2", Healthcheck: tc.asked}, nil, nil)
		if err != nil {
			t.Fatalf("%s: ContainerCreate: %v", name, err)
		}
		in, err := c.ContainerInspectFull(ctx, id)
		if err != nil {
			t.Fatalf("%s: ContainerInspectFull: %v", name, err)
		}
		if !reflect.DeepEqual(in.Config.Healthcheck, tc.want) {
			t.Errorf("%s: health check = %+v, want %+v", name, in.Config.Healthcheck, tc.want)
		}
	}
}

func TestFakeCreatedContainer(t *testing.T) {
	const imageID = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	old := running("old-id", "old")
	old.Networks = map[string]dockertest.FakeEndpoint{"front": {NetworkID: "n-front", IPv4: "10.0.0.9", MAC: "02:00:00:00:00:09"}}
	c, _ := lifecycleFake(t, dockertest.FakeConfig{
		Containers: []dockertest.FakeContainer{old},
		Images: []dockertest.FakeImage{{
			ID: imageID, RepoTags: []string{"app:2"}, Env: []string{"FROM_IMAGE=1", "BOTH=image"},
			Cmd: []string{"serve"}, Entrypoint: []string{"/app"}, User: "10001", WorkingDir: "/srv",
			Labels: map[string]string{"from": "image"}, Volumes: []string{"/data", "/cache"},
		}},
		Networks: []dockertest.FakeNetwork{
			{ID: "n-front", Name: "front", Driver: "bridge", Scope: "local"},
			{ID: "n-back", Name: "back", Driver: "bridge", Scope: "local"},
		},
	})
	ctx := testsupport.Context(t)

	port := network.MustParsePort("80/tcp")
	host := &container.HostConfig{
		Binds:         []string{"vol:/data", "/etc:/host-etc:ro"},
		Mounts:        []mount.Mount{{Type: mount.TypeTmpfs, Target: "/scratch"}},
		PortBindings:  network.PortMap{port: {{HostPort: "8080"}}},
		GroupAdd:      []string{"999"},
		CapAdd:        []string{"NET_ADMIN"},
		NetworkMode:   "front",
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyUnlessStopped},
	}
	mac := network.HardwareAddr{0x02, 0, 0, 0, 0, 0x01}
	front := &network.EndpointSettings{
		Aliases: []string{"web"}, MacAddress: mac,
		IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: netip.MustParseAddr("10.0.0.5")},
		DriverOpts: map[string]string{"o": "1"},
	}
	id, _, err := c.ContainerCreate(ctx, "new",
		&container.Config{Image: "app:2", Env: []string{"BOTH=mine"}, Labels: map[string]string{"a": "b"}}, host,
		&network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{"front": front}})
	if err != nil {
		t.Fatalf("ContainerCreate: %v", err)
	}
	if err := c.NetworkConnectEndpoint(ctx, "back", id, &network.EndpointSettings{Aliases: []string{"db"}}); err != nil {
		t.Fatalf("NetworkConnectEndpoint: %v", err)
	}

	check := func(state string, in container.InspectResponse) {
		t.Helper()
		if in.ID != id || in.Image != imageID || in.Name != "/new" || in.Config.Image != "app:2" {
			t.Errorf("%s: ID, image ID, name, image = %q %q %q %q", state, in.ID, in.Image, in.Name, in.Config.Image)
		}
		mounts := map[string]container.MountPoint{}
		for _, m := range in.Mounts {
			mounts[m.Destination] = m
		}
		if got := slices.Sorted(maps.Keys(mounts)); !slices.Equal(got, []string{"/cache", "/data", "/host-etc", "/scratch"}) {
			t.Fatalf("%s: mounts at %v", state, got)
		}
		if m := mounts["/data"]; m.Type != mount.TypeVolume || m.Name != "vol" || !m.RW || m.Driver != "local" {
			t.Errorf("%s: /data = %+v, want the volume vol", state, m)
		}
		if m := mounts["/host-etc"]; m.Type != mount.TypeBind || m.Source != "/etc" || m.RW || m.Mode != "ro" {
			t.Errorf("%s: /host-etc = %+v, want a read-only bind of /etc", state, m)
		}
		if m := mounts["/scratch"]; m.Type != mount.TypeTmpfs {
			t.Errorf("%s: /scratch = %+v, want a tmpfs", state, m)
		}
		if m := mounts["/cache"]; m.Type != mount.TypeVolume || len(m.Name) != 64 {
			t.Errorf("%s: /cache = %+v, want an anonymous volume", state, m)
		}
		if !slices.Equal(in.HostConfig.Binds, host.Binds) || !slices.Equal(in.HostConfig.GroupAdd, host.GroupAdd) ||
			!slices.Equal(in.HostConfig.CapAdd, []string{"CAP_NET_ADMIN"}) || in.HostConfig.RestartPolicy != host.RestartPolicy ||
			!reflect.DeepEqual(in.HostConfig.PortBindings, host.PortBindings) || in.HostConfig.NetworkMode != "front" {
			t.Errorf("%s: host config = %+v", state, in.HostConfig)
		}
		if in.Config.Labels["a"] != "b" || in.Config.Labels["from"] != "image" {
			t.Errorf("%s: labels = %v, want the container's and the image's", state, in.Config.Labels)
		}
		if !slices.Equal(in.Config.Env, []string{"FROM_IMAGE=1", "BOTH=mine"}) || !slices.Equal(in.Config.Cmd, []string{"serve"}) ||
			!slices.Equal(in.Config.Entrypoint, []string{"/app"}) || in.Config.User != "10001" || in.Config.WorkingDir != "/srv" ||
			in.Config.Hostname != id[:12] {
			t.Errorf("%s: config = %+v, want the image's settings under the container's own", state, in.Config)
		}
		f := in.NetworkSettings.Networks["front"]
		b := in.NetworkSettings.Networks["back"]
		if f == nil || b == nil {
			t.Fatalf("%s: networks = %v", state, in.NetworkSettings.Networks)
		}
		if !slices.Equal(f.Aliases, []string{"web"}) || !slices.Equal(b.Aliases, []string{"db"}) || f.DriverOpts["o"] != "1" ||
			f.IPAMConfig == nil || f.IPAMConfig.IPv4Address.String() != "10.0.0.5" {
			t.Errorf("%s: front = %+v, back = %+v, want what was asked for", state, f, b)
		}
	}
	down := func(state string, in container.InspectResponse) {
		t.Helper()
		for name, es := range in.NetworkSettings.Networks {
			if len(es.MacAddress) != 0 || es.IPAddress.IsValid() || es.EndpointID != "" {
				t.Errorf("%s: %s has a MAC %s, address %s or endpoint %q", state, name, es.MacAddress, es.IPAddress, es.EndpointID)
			}
		}
		if len(in.NetworkSettings.Ports) != 0 {
			t.Errorf("%s: ports = %v, want none", state, in.NetworkSettings.Ports)
		}
	}

	in := inspect(t, c, id)
	check("created", in)
	// Engine 29 shows a chosen MAC address before the first start, and makes none up.
	if f, b := in.NetworkSettings.Networks["front"], in.NetworkSettings.Networks["back"]; f.MacAddress.String() != mac.String() ||
		len(b.MacAddress) != 0 || f.IPAddress.IsValid() || b.IPAddress.IsValid() || f.EndpointID != "" || len(in.NetworkSettings.Ports) != 0 {
		t.Errorf("created: front = %+v, back = %+v, ports = %v, want the chosen MAC and nothing the engine makes", f, b, in.NetworkSettings.Ports)
	}
	if in.State.Status != "created" || in.State.StartedAt != zeroTime || in.State.FinishedAt != zeroTime {
		t.Errorf("created: state = %+v", in.State)
	}
	if got := in.NetworkSettings.Networks["front"].NetworkID; got != "" {
		t.Errorf("created: the network ID is %q before the first start", got)
	}

	act(t, c, id, dockerx.VerbStart)
	in = inspect(t, c, id)
	check("running", in)
	f, b := in.NetworkSettings.Networks["front"], in.NetworkSettings.Networks["back"]
	if f.MacAddress.String() != mac.String() || len(b.MacAddress) == 0 || !f.IPAddress.IsValid() || f.NetworkID != "n-front" || f.EndpointID == "" {
		t.Errorf("running: front = %+v, back = %+v, want the chosen MAC, a generated one and the addresses", f, b)
	}
	if got := in.NetworkSettings.Ports[port]; len(got) == 0 || got[0].HostPort != "8080" {
		t.Errorf("running: ports = %v", in.NetworkSettings.Ports)
	}
	if in.State.StartedAt == zeroTime {
		t.Errorf("running: started at %q", in.State.StartedAt)
	}

	act(t, c, id, dockerx.VerbStop)
	in = inspect(t, c, id)
	check("stopped", in)
	down("stopped", in)
	if got := in.NetworkSettings.Networks["front"].NetworkID; got != "n-front" {
		t.Errorf("stopped: the network ID is %q, want it kept", got)
	}

	// A configured container that the fake stops loses its addresses the same way (D-60).
	if got := inspect(t, c, "old").NetworkSettings.Networks["front"].MacAddress.String(); got != "02:00:00:00:00:09" {
		t.Errorf("old, running: MAC = %q", got)
	}
	act(t, c, "old-id", dockerx.VerbStop)
	down("old, stopped", inspect(t, c, "old"))
}

func TestFakeLifecycle(t *testing.T) {
	keeps := running("keeps-id", "keeps")
	keeps.Health = "healthy"
	c, fake := lifecycleFake(t, dockertest.FakeConfig{
		Containers:      []dockertest.FakeContainer{keeps, running("once-id", "once"), running("retry-id", "retry")},
		RestartPolicies: map[string]string{"keeps-id": "unless-stopped", "retry-id": "on-failure:1"},
	})
	ctx := testsupport.Context(t)
	const configured = "2026-01-02T03:04:05Z"

	// A container with a restart policy comes back, and the engine counts it.
	fake.Exit("keeps", 2)
	in := inspect(t, c, "keeps")
	if !in.State.Running || in.RestartCount != 1 || in.State.StartedAt == configured || in.State.ExitCode != 0 {
		t.Errorf("after the first exit: running %t, restarts %d, started %q, exit %d", in.State.Running, in.RestartCount, in.State.StartedAt, in.State.ExitCode)
	}
	first := in.State.StartedAt
	fake.Exit("keeps", 2)
	if in = inspect(t, c, "keeps"); in.RestartCount != 2 || in.State.StartedAt == first {
		t.Errorf("after the second exit: restarts %d, started %q", in.RestartCount, in.State.StartedAt)
	}

	// A person's restart starts the count again.
	second := in.State.StartedAt
	fake.RestartContainer("keeps")
	if in = inspect(t, c, "keeps"); !in.State.Running || in.RestartCount != 0 || in.State.StartedAt == second {
		t.Errorf("after a restart: running %t, restarts %d, started %q", in.State.Running, in.RestartCount, in.State.StartedAt)
	}

	// A container without a policy stays down.
	fake.Exit("once", 3)
	in = inspect(t, c, "once")
	if in.State.Running || in.State.Status != "exited" || in.State.ExitCode != 3 || in.RestartCount != 0 ||
		in.State.StartedAt != configured || in.State.FinishedAt == "" {
		t.Errorf("once after its exit: %+v, restarts %d", in.State, in.RestartCount)
	}

	// on-failure gives up when its retries are used.
	fake.Exit("retry", 1)
	if in = inspect(t, c, "retry"); !in.State.Running || in.RestartCount != 1 {
		t.Errorf("retry after one failure: running %t, restarts %d", in.State.Running, in.RestartCount)
	}
	fake.Exit("retry", 1)
	if in = inspect(t, c, "retry"); in.State.Running || in.State.ExitCode != 1 || in.RestartCount != 1 {
		t.Errorf("retry after two failures: running %t, exit %d, restarts %d", in.State.Running, in.State.ExitCode, in.RestartCount)
	}

	// Health carries the checks and when they began.
	t0 := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	fake.SetHealth("keeps", "unhealthy", t0)
	h := inspect(t, c, "keeps").State.Health
	if h == nil || h.Status != "unhealthy" || h.FailingStreak != 1 || len(h.Log) != 1 || !h.Log[0].Start.Equal(t0) || h.Log[0].ExitCode == 0 {
		t.Fatalf("health = %+v, want one failed check at %s", h, t0)
	}
	fake.SetHealth("keeps", "healthy", t0.Add(time.Second))
	h = inspect(t, c, "keeps").State.Health
	if h.Status != "healthy" || h.FailingStreak != 0 || len(h.Log) != 2 || h.Log[1].ExitCode != 0 {
		t.Errorf("health = %+v, want healthy after two checks", h)
	}
	fake.RestartContainer("keeps")
	if h = inspect(t, c, "keeps").State.Health; h == nil || h.Status != "starting" || len(h.Log) != 0 {
		t.Errorf("health after a restart = %+v, want starting with no checks", h)
	}

	// Await sees a change that no request made.
	done := make(chan error, 1)
	go func() {
		done <- fake.Await(ctx, func() bool {
			in, err := c.ContainerInspectFull(ctx, "keeps")
			return cerrdefs.IsNotFound(err) && in.ID == ""
		})
	}()
	fake.Remove("keeps")
	if err := testsupport.Await(t, "Await to see the removal", done); err != nil {
		t.Fatalf("Await: %v", err)
	}
	// Gone, its restart policy too.
	if _, err := c.ContainerInspectFull(ctx, "keeps-id"); !dockerx.IsNotFound(err) {
		t.Errorf("inspect of a removed container = %v, want not found", err)
	}
}

func TestFakeWriteFault(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fault   dockertest.Fault
		ok      func(error) bool
		applied bool
	}{
		{"none", dockertest.FaultNone, func(err error) bool { return err == nil }, true},
		{"403", dockertest.FaultStatus(403), cerrdefs.IsPermissionDenied, false},
		{"405", dockertest.FaultStatus(405), func(err error) bool { return err != nil && !cerrdefs.IsNotFound(err) }, false},
		{"500", dockertest.FaultStatus(500), cerrdefs.IsInternal, false},
		{"before", dockertest.FaultBefore, func(err error) bool { return err != nil && !cerrdefs.IsInternal(err) }, false},
		{"after", dockertest.FaultAfter, func(err error) bool { return err != nil && !cerrdefs.IsInternal(err) }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var seen []string
			c, fake := lifecycleFake(t, dockertest.FakeConfig{
				Containers: []dockertest.FakeContainer{running("web-id", "web")},
				WriteFault: func(method, path string) dockertest.Fault {
					seen = append(seen, method+" "+path)
					return tc.fault
				},
			})
			err := c.ContainerRename(testsupport.Context(t), "web-id", "renamed")
			if !tc.ok(err) {
				t.Errorf("rename = %v", err)
			}
			if got := inspect(t, c, "web-id").Name == "/renamed"; got != tc.applied {
				t.Errorf("applied = %t, want %t", got, tc.applied)
			}
			if !slices.Equal(seen, []string{"POST /containers/web-id/rename"}) {
				t.Errorf("the fault function saw %v", seen)
			}
			if got := fake.Writes(); !slices.Equal(got, []string{"POST /containers/web-id/rename?name=renamed"}) {
				t.Errorf("writes = %v, want the one write whatever its end", got)
			}
		})
	}

	t.Run("every kind of write", func(t *testing.T) {
		var seen []string
		c, _ := lifecycleFake(t, dockertest.FakeConfig{
			Containers: []dockertest.FakeContainer{running("web-id", "web")},
			WriteFault: func(method, path string) dockertest.Fault {
				seen = append(seen, method+" "+path)
				return dockertest.FaultStatus(500)
			},
		})
		ctx := testsupport.Context(t)
		_, _, createErr := c.ContainerCreate(ctx, "new", &container.Config{Image: "app:2"}, &container.HostConfig{}, nil)
		for what, err := range map[string]error{
			"create": createErr,
			"stop":   c.ContainerAction(ctx, "web-id", dockerx.VerbStop, dockerx.ActionOptions{}),
			"remove": c.ContainerRemove(ctx, "web-id", dockerx.RemoveOptions{}),
			"update": c.ContainerRestartPolicy(ctx, "web-id", container.RestartPolicy{Name: "no"}),
		} {
			if !cerrdefs.IsInternal(err) {
				t.Errorf("%s = %v, want the engine's 500", what, err)
			}
		}
		if len(seen) != 4 || !strings.HasPrefix(seen[0], "POST /containers/create") {
			t.Errorf("the fault function saw %v", seen)
		}
		if in := inspect(t, c, "web"); !in.State.Running {
			t.Errorf("state = %+v, want nothing to have taken effect", in.State)
		}
	})

	t.Run("a slow engine", func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		c, fake := lifecycleFake(t, dockertest.FakeConfig{
			Containers: []dockertest.FakeContainer{running("web-id", "web")},
			WriteFault: func(string, string) dockertest.Fault {
				entered <- struct{}{}
				<-release
				return dockertest.FaultNone
			},
		})
		ctx := testsupport.Context(t)
		stop := func() chan error {
			done := make(chan error, 1)
			go func() { done <- c.ContainerAction(ctx, "web-id", dockerx.VerbStop, dockerx.ActionOptions{}) }()
			if _, err := awaitSignal(ctx, entered); err != nil {
				t.Fatalf("the stop was never held: %v", err)
			}
			return done
		}

		done := stop()
		if in := inspect(t, c, "web"); !in.State.Running {
			t.Errorf("state while the stop is held = %+v", in.State)
		}
		select {
		case err := <-done:
			t.Fatalf("the held stop returned: %v", err)
		default:
		}
		release <- struct{}{}
		if err := testsupport.Await(t, "the stop to return", done); err != nil {
			t.Fatalf("stop: %v", err)
		}
		if in := inspect(t, c, "web"); in.State.Running {
			t.Errorf("state after the stop = %+v", in.State)
		}

		// A held write meets the engine as it is when it goes on.
		done = stop()
		fake.Remove("web")
		release <- struct{}{}
		if err := testsupport.Await(t, "the stop of a removed container", done); !dockerx.IsNotFound(err) {
			t.Errorf("stop of a container removed meanwhile = %v, want not found", err)
		}
	})
}

// awaitSignal waits for a value on ch or for the end of ctx.
func awaitSignal(ctx context.Context, ch <-chan struct{}) (struct{}, error) {
	select {
	case v := <-ch:
		return v, nil
	case <-ctx.Done():
		return struct{}{}, ctx.Err()
	}
}

func TestFakeEngineRestart(t *testing.T) {
	names := []string{"always", "unless", "failure", "no", "stopped-always", "stopped-unless", "stopped-no", "crashed"}
	policies := map[string]string{
		"always": "always", "unless": "unless-stopped", "failure": "on-failure", "no": "no",
		"stopped-always": "always", "stopped-unless": "unless-stopped", "stopped-no": "no", "crashed": "on-failure:1",
	}
	var containers []dockertest.FakeContainer
	for _, n := range names {
		containers = append(containers, running(n, n))
	}
	c, fake := lifecycleFake(t, dockertest.FakeConfig{Containers: containers, RestartPolicies: policies})
	ctx := testsupport.Context(t)
	for _, n := range []string{"stopped-always", "stopped-unless", "stopped-no"} {
		act(t, c, n, dockerx.VerbStop)
	}
	fake.Exit("crashed", 3)
	fake.Exit("crashed", 3)
	fake.Exit("unless", 1)
	made, _, err := c.ContainerCreate(ctx, "made", &container.Config{Image: "app:2"},
		&container.HostConfig{RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyAlways}}, nil)
	if err != nil {
		t.Fatalf("ContainerCreate: %v", err)
	}
	before := map[string]string{}
	for _, n := range names {
		before[n] = inspect(t, c, n).State.StartedAt
	}

	fake.RestartEngine()

	// What Docker 24 and 29 do: see the summary of plan 52-02.
	up := map[string]bool{"always": true, "unless": true, "failure": true, "stopped-always": true}
	for _, n := range names {
		in := inspect(t, c, n)
		if in.State.Running != up[n] {
			t.Errorf("%s: running = %t, want %t", n, in.State.Running, up[n])
		}
		if changed := in.State.StartedAt != before[n]; changed != up[n] {
			t.Errorf("%s: StartedAt changed = %t, want %t", n, changed, up[n])
		}
		wantCount := 0
		if n == "crashed" {
			wantCount = 1
		}
		if in.RestartCount != wantCount {
			t.Errorf("%s: restarts = %d, want %d", n, in.RestartCount, wantCount)
		}
	}
	if in := inspect(t, c, made); in.State.Status != "created" || in.State.StartedAt != zeroTime {
		t.Errorf("a container that never ran: %+v, want it still created", in.State)
	}
}
