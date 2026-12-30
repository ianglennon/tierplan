// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package launch

import (
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/updatehelper"
)

const (
	updateID   = "0199b7c2-3333-7000-8000-000000000003"
	helperName = updatehelper.NamePrefix + updateID
	socket     = "/var/run/docker.sock"
)

var (
	oldImageID = "sha256:" + strings.Repeat("1", 64)
	newImageID = "sha256:" + strings.Repeat("2", 64)
	created    = time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
)

func testPlan() selfupdatewire.Plan {
	return selfupdatewire.Plan{
		UpdateID: updateID, CreatedAt: created,
		From: selfupdatewire.Release{Version: "v0.5.0", Image: "registry.example/tierplan:0.5.0", ImageID: oldImageID},
		To:   selfupdatewire.Release{Version: "v0.5.1", Image: "registry.example/tierplan:0.5.1", ImageID: newImageID},
		Server: selfupdatewire.Server{
			ContainerID: strings.Repeat("ab", 32), Name: "tierplan", DataDir: "/data", SocketPath: socket,
			RestartPolicy: selfupdatewire.RestartPolicy{Name: "unless-stopped"},
		},
		Snapshot: "preupdate-v0.5.0-20270102T100000Z.db",
		JobID:    "job-1", Actor: selfupdatewire.Actor{ID: "user-1", Name: "admin"},
	}
}

// recorded is the inspect of a server started with docker run, as an engine gave it. Its environment holds canaries.
func recorded(t *testing.T) container.InspectResponse {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "testdata", "docker-run.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc container.InspectResponse
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func volumeAt(name, at string) container.MountPoint {
	return container.MountPoint{Type: mount.TypeVolume, Name: name, Source: "/var/lib/docker/volumes/" + name + "/_data", Destination: at, Driver: "local", Mode: "z", RW: true}
}

func bindAt(source, at string) container.MountPoint {
	return container.MountPoint{Type: mount.TypeBind, Source: source, Destination: at, RW: true, Propagation: mount.PropagationRPrivate}
}

// mounted gives doc exactly these mounts: the mount points, and the -v and --mount entries they were asked for with.
func mounted(doc *container.InspectResponse, binds []string, mounts []mount.Mount, points ...container.MountPoint) {
	doc.HostConfig.Binds, doc.HostConfig.Mounts, doc.Mounts = binds, mounts, points
}

// expected is the helper of testPlan on a server with the usual two mounts.
func expected() (*container.Config, *container.HostConfig) {
	return &container.Config{
		Image: oldImageID, User: "1000:1000",
		Entrypoint:  []string{"/usr/local/bin/tierplan"},
		Cmd:         []string{"update-helper"},
		Env:         []string{"DOCKER_HOST=unix:///var/run/docker.sock", "TIERPLAN_DATA_DIR=/data", "TIERPLAN_UPDATE_ID=" + updateID},
		Labels:      map[string]string{"tierplan.role": "update-helper", "tierplan.keep": "true"},
		Healthcheck: &container.HealthConfig{Test: []string{"NONE"}},
	}, &container.HostConfig{
		NetworkMode: "none", ReadonlyRootfs: true, CapDrop: []string{"ALL"},
		SecurityOpt:   []string{"no-new-privileges"},
		GroupAdd:      []string{"998"},
		Binds:         []string{"tp51-rec-run-data:/data", "/var/run/docker.sock:/var/run/docker.sock"},
		RestartPolicy: container.RestartPolicy{Name: "unless-stopped"},
	}
}

// same fails the test with every setting of got that is not as want has it.
func same(t *testing.T, what string, got, want any) {
	t.Helper()
	fields := func(v any) map[string]json.RawMessage {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]json.RawMessage{}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	g, w := fields(got), fields(want)
	for name := range w {
		if _, ok := g[name]; !ok {
			g[name] = nil
		}
	}
	for name, value := range g {
		if string(value) != string(w[name]) {
			t.Errorf("%s.%s is %s, want %s", what, name, value, w[name])
		}
	}
}

// spec is Spec, and checks the name.
func spec(t *testing.T, doc container.InspectResponse, plan selfupdatewire.Plan) (*container.Config, *container.HostConfig) {
	t.Helper()
	name, cfg, host, err := Spec(doc, plan, 998)
	if err != nil {
		t.Fatal(err)
	}
	if name != helperName {
		t.Errorf("the name is %q, want %q", name, helperName)
	}
	return cfg, host
}

func TestHelperSpec(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		change func(*container.InspectResponse, *selfupdatewire.Plan)
		want   func(*container.Config, *container.HostConfig)
	}{
		"a named volume and the usual socket": {},
		"a bind for data": {
			change: func(d *container.InspectResponse, _ *selfupdatewire.Plan) {
				mounted(d, []string{"/srv/tierplan:/data", socket + ":" + socket}, nil,
					bindAt("/srv/tierplan", "/data"), bindAt(socket, socket))
			},
			want: func(_ *container.Config, h *container.HostConfig) {
				h.Binds = []string{"/srv/tierplan:/data", socket + ":" + socket}
			},
		},
		"a socket in another place": {
			change: func(d *container.InspectResponse, p *selfupdatewire.Plan) {
				p.Server.SocketPath = "/run/engine.sock"
				mounted(d, []string{"data:/data", "/run/user/1000/docker.sock:/run/engine.sock"}, nil,
					volumeAt("data", "/data"), bindAt("/run/user/1000/docker.sock", "/run/engine.sock"))
			},
			want: func(c *container.Config, h *container.HostConfig) {
				c.Env[0] = "DOCKER_HOST=unix:///run/engine.sock"
				h.Binds = []string{"data:/data", "/run/user/1000/docker.sock:/run/engine.sock"}
			},
		},
		"a directory mount that covers the socket": {
			change: func(d *container.InspectResponse, p *selfupdatewire.Plan) {
				p.Server.SocketPath = "/host/run/docker.sock"
				mounted(d, []string{"data:/data", "/var/run:/host/run/:ro"}, nil,
					volumeAt("data", "/data"), bindAt("/var/run", "/host/run"))
			},
			want: func(c *container.Config, h *container.HostConfig) {
				c.Env[0] = "DOCKER_HOST=unix:///host/run/docker.sock"
				h.Binds = []string{"data:/data", "/var/run:/host/run/:ro"}
			},
		},
		"one mount as --mount and one as -v, with their options": {
			change: func(d *container.InspectResponse, _ *selfupdatewire.Plan) {
				mounted(d, []string{socket + ":" + socket + ":ro,rslave,Z"},
					[]mount.Mount{{Type: mount.TypeVolume, Source: "data", Target: "/data", VolumeOptions: &mount.VolumeOptions{NoCopy: true, Subpath: "tp"}}},
					volumeAt("data", "/data"), bindAt(socket, socket))
			},
			want: func(_ *container.Config, h *container.HostConfig) {
				h.Binds = []string{socket + ":" + socket + ":ro,rslave,Z"}
				h.Mounts = []mount.Mount{{Type: mount.TypeVolume, Source: "data", Target: "/data", VolumeOptions: &mount.VolumeOptions{NoCopy: true, Subpath: "tp"}}}
			},
		},
		"a volume that --mount made without a name is mounted by the name it has": {
			change: func(d *container.InspectResponse, _ *selfupdatewire.Plan) {
				mounted(d, []string{socket + ":" + socket}, []mount.Mount{{Type: mount.TypeVolume, Target: "/data"}},
					volumeAt("3f9a", "/data"), bindAt(socket, socket))
			},
			want: func(_ *container.Config, h *container.HostConfig) {
				h.Binds = []string{socket + ":" + socket}
				h.Mounts = []mount.Mount{{Type: mount.TypeVolume, Source: "3f9a", Target: "/data"}}
			},
		},
		"mounts that came with --volumes-from": {
			change: func(d *container.InspectResponse, _ *selfupdatewire.Plan) {
				sock := bindAt(socket, socket)
				sock.RW = false
				mounted(d, nil, nil, volumeAt("data", "/data"), sock)
			},
			want: func(_ *container.Config, h *container.HostConfig) {
				h.Binds = nil
				h.Mounts = []mount.Mount{
					{Type: mount.TypeVolume, Source: "data", Target: "/data"},
					{Type: mount.TypeBind, Source: socket, Target: socket, ReadOnly: true, BindOptions: &mount.BindOptions{Propagation: mount.PropagationRPrivate}},
				}
			},
		},
		"a folder of the data directory that is mounted on its own comes too": {
			change: func(d *container.InspectResponse, _ *selfupdatewire.Plan) {
				mounted(d, []string{"data:/data", socket + ":" + socket, "/mnt/nas:/data/backups", "certs:/certs"},
					[]mount.Mount{{Type: mount.TypeVolume, Source: "git", Target: "/data/git"}},
					volumeAt("data", "/data"), bindAt(socket, socket), bindAt("/mnt/nas", "/data/backups"),
					volumeAt("certs", "/certs"), volumeAt("git", "/data/git"))
			},
			want: func(_ *container.Config, h *container.HostConfig) {
				h.Binds = []string{"data:/data", socket + ":" + socket, "/mnt/nas:/data/backups"}
				h.Mounts = []mount.Mount{{Type: mount.TypeVolume, Source: "git", Target: "/data/git"}}
			},
		},
		// Of a bind mount further up only the folder that is the data directory goes to the helper: the rest of it, which
		// can be a compose project with its files, does not (D-39).
		"the data reached through a folder further up, as -v": {
			change: func(d *container.InspectResponse, p *selfupdatewire.Plan) {
				p.Server.DataDir = "/srv/app/data"
				mounted(d, []string{"/opt/app/:/srv/app:ro,rslave", socket + ":" + socket}, nil,
					bindAt("/opt/app", "/srv/app"), bindAt(socket, socket))
			},
			want: func(c *container.Config, h *container.HostConfig) {
				c.Env[1] = "TIERPLAN_DATA_DIR=/srv/app/data"
				h.Binds = []string{"/opt/app/data:/srv/app/data:ro,rslave", socket + ":" + socket}
				h.Tmpfs = map[string]string{"/data": ""}
			},
		},
		"the data reached through a folder further up, as --mount": {
			change: func(d *container.InspectResponse, p *selfupdatewire.Plan) {
				p.Server.DataDir = "/data/tp"
				mounted(d, []string{socket + ":" + socket}, []mount.Mount{{Type: mount.TypeBind, Source: "/opt/app", Target: "/data"}},
					bindAt("/opt/app", "/data"), bindAt(socket, socket))
			},
			want: func(c *container.Config, h *container.HostConfig) {
				c.Env[1] = "TIERPLAN_DATA_DIR=/data/tp"
				h.Binds = []string{socket + ":" + socket}
				h.Mounts = []mount.Mount{{Type: mount.TypeBind, Source: "/opt/app/tp", Target: "/data/tp"}}
				// Under the data, so that the engine makes no new volume for the image's.
				h.Tmpfs = map[string]string{"/data": ""}
			},
		},
		"the data reached through a folder further up, with --volumes-from": {
			change: func(d *container.InspectResponse, p *selfupdatewire.Plan) {
				p.Server.DataDir = "/srv/app/data"
				mounted(d, nil, nil, bindAt("/opt/app", "/srv/app"), bindAt(socket, socket))
			},
			want: func(c *container.Config, h *container.HostConfig) {
				c.Env[1] = "TIERPLAN_DATA_DIR=/srv/app/data"
				h.Binds = nil
				private := &mount.BindOptions{Propagation: mount.PropagationRPrivate}
				h.Mounts = []mount.Mount{
					{Type: mount.TypeBind, Source: "/opt/app/data", Target: "/srv/app/data", BindOptions: private},
					{Type: mount.TypeBind, Source: socket, Target: socket, BindOptions: private},
				}
				h.Tmpfs = map[string]string{"/data": ""}
			},
		},
		"a socket in the data directory, on the data's own mount": {
			change: func(d *container.InspectResponse, p *selfupdatewire.Plan) {
				p.Server.SocketPath = "/data/engine.sock"
				mounted(d, []string{"data:/data"}, nil, volumeAt("data", "/data"))
			},
			want: func(c *container.Config, h *container.HostConfig) {
				c.Env[0] = "DOCKER_HOST=unix:///data/engine.sock"
				h.Binds = []string{"data:/data"}
			},
		},
		"label and AppArmor options, and no other": {
			change: func(d *container.InspectResponse, _ *selfupdatewire.Plan) {
				d.HostConfig.SecurityOpt = []string{"seccomp=unconfined", "label=type:container_runtime_t", "label:disable",
					"no-new-privileges", "apparmor=unconfined", "apparmor:docker-default", "systempaths=unconfined"}
			},
			want: func(_ *container.Config, h *container.HostConfig) {
				h.SecurityOpt = []string{"no-new-privileges", "label=type:container_runtime_t", "label:disable",
					"apparmor=unconfined", "apparmor:docker-default"}
			},
		},
		"the server's groups and the group it is told to join": {
			change: func(d *container.InspectResponse, _ *selfupdatewire.Plan) {
				d.HostConfig.GroupAdd = []string{"2000", "998"}
				d.Config.Env = append(d.Config.Env, "TIERPLAN_DOCKER_GID=1234")
			},
			want: func(_ *container.Config, h *container.HostConfig) { h.GroupAdd = []string{"998", "1234", "2000"} },
		},
		"the host's user namespace": {
			change: func(d *container.InspectResponse, _ *selfupdatewire.Plan) { d.HostConfig.UsernsMode = "host" },
			want:   func(_ *container.Config, h *container.HostConfig) { h.UsernsMode = "host" },
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			doc, plan := recorded(t), testPlan()
			if tc.change != nil {
				tc.change(&doc, &plan)
			}
			cfg, host := spec(t, doc, plan)
			wantCfg, wantHost := expected()
			if tc.want != nil {
				tc.want(wantCfg, wantHost)
			}
			same(t, "Config", cfg, wantCfg)
			same(t, "HostConfig", host, wantHost)
		})
	}
}

// The image declares /data as a volume: with the data somewhere else the engine would make an anonymous one for the
// helper, unless something else is there.
func TestHelperSpecOtherDataDir(t *testing.T) {
	t.Parallel()
	t.Run("away from /data", func(t *testing.T) {
		doc, plan := recorded(t), testPlan()
		plan.Server.DataDir = "/var/lib/tierplan"
		mounted(&doc, []string{"data:/var/lib/tierplan", socket + ":" + socket}, nil,
			volumeAt("data", "/var/lib/tierplan"), volumeAt("3f9a", "/data"), bindAt(socket, socket))
		cfg, host := spec(t, doc, plan)
		wantCfg, wantHost := expected()
		wantCfg.Env[1] = "TIERPLAN_DATA_DIR=/var/lib/tierplan"
		wantHost.Binds = []string{"data:/var/lib/tierplan", socket + ":" + socket}
		wantHost.Tmpfs = map[string]string{"/data": ""}
		same(t, "Config", cfg, wantCfg)
		same(t, "HostConfig", host, wantHost)
	})
	t.Run("below a mount at /data", func(t *testing.T) {
		doc, plan := recorded(t), testPlan()
		plan.Server.DataDir = "/data/tp"
		mounted(&doc, []string{"data:/data", socket + ":" + socket}, nil, volumeAt("data", "/data"), bindAt(socket, socket))
		cfg, host := spec(t, doc, plan)
		if host.Tmpfs != nil {
			t.Errorf("a tmpfs %v over the mount that holds the data", host.Tmpfs)
		}
		if !slices.Contains(cfg.Env, "TIERPLAN_DATA_DIR=/data/tp") {
			t.Errorf("the variables are %q", cfg.Env)
		}
	})
}

func TestHelperSpecRefuses(t *testing.T) {
	t.Parallel()
	tmpfs := func(at string) func(*container.InspectResponse, *selfupdatewire.Plan) {
		return func(d *container.InspectResponse, _ *selfupdatewire.Plan) {
			d.HostConfig.Tmpfs = map[string]string{at: ""}
		}
	}
	cases := map[string]func(*container.InspectResponse, *selfupdatewire.Plan){
		"no mount covers the data directory": func(d *container.InspectResponse, _ *selfupdatewire.Plan) {
			mounted(d, []string{socket + ":" + socket}, nil, bindAt(socket, socket))
		},
		"no mount covers the socket": func(d *container.InspectResponse, _ *selfupdatewire.Plan) {
			mounted(d, []string{"data:/data"}, nil, volumeAt("data", "/data"))
		},
		"one mount above the data directory and the socket": func(d *container.InspectResponse, p *selfupdatewire.Plan) {
			p.Server.DataDir, p.Server.SocketPath = "/host/tierplan", "/host/docker.sock"
			mounted(d, []string{"/:/host"}, nil, bindAt("/", "/host"))
		},
		"the data directory in memory": func(d *container.InspectResponse, _ *selfupdatewire.Plan) {
			mounted(d, []string{socket + ":" + socket}, nil, bindAt(socket, socket))
			d.HostConfig.Tmpfs = map[string]string{"/data": ""}
		},
		"the socket in memory": func(d *container.InspectResponse, p *selfupdatewire.Plan) {
			p.Server.SocketPath = "/mem/docker.sock"
			d.HostConfig.Tmpfs = map[string]string{"/mem": ""}
		},
		"the snapshots in memory":       tmpfs("/data/backups"),
		"the exchange folder in memory": tmpfs("/data/selfupdate"),
		"a relative data directory": func(_ *container.InspectResponse, p *selfupdatewire.Plan) {
			p.Server.DataDir = "data"
		},
		"no socket path": func(_ *container.InspectResponse, p *selfupdatewire.Plan) { p.Server.SocketPath = "" },
		"no old image":   func(_ *container.InspectResponse, p *selfupdatewire.Plan) { p.From.ImageID = "" },
		"no update ID":   func(_ *container.InspectResponse, p *selfupdatewire.Plan) { p.UpdateID = "" },
		"an inspect without a host configuration": func(d *container.InspectResponse, _ *selfupdatewire.Plan) {
			d.HostConfig = nil
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			doc, plan := recorded(t), testPlan()
			change(&doc, &plan)
			_, cfg, host, err := Spec(doc, plan, 998)
			if err == nil || cfg != nil || host != nil {
				t.Errorf("Spec gives %v, %v with the error %v, want an error and no container", cfg, host, err)
			}
		})
	}
}

// The helper holds the socket, so nothing of the server comes with it: T-52-32 and T-52-35.
func TestHelperSpecLeavesOut(t *testing.T) {
	t.Parallel()
	doc, plan := recorded(t), testPlan()
	doc.Config.Env = append(doc.Config.Env, "TIERPLAN_LOG_LEVEL=canary-level")
	doc.Config.Labels = map[string]string{
		"com.docker.compose.project": "tp", "com.docker.swarm.service.name": "tp", "com.example.mine": "canary",
	}
	doc.Config.ExposedPorts = network.PortSet{network.MustParsePort("7480/tcp"): {}}
	h := doc.HostConfig
	h.Privileged, h.CapAdd, h.PidMode, h.IpcMode = true, []string{"SYS_ADMIN"}, "host", "host"
	h.Devices = []container.DeviceMapping{{PathOnHost: "/dev/sda", PathInContainer: "/dev/sda"}}
	h.ExtraHosts, h.DNS = []string{"canary:10.0.0.1"}, []netip.Addr{netip.MustParseAddr("10.0.0.53")}
	h.VolumesFrom, h.Links = []string{"canary"}, []string{"canary:db"}
	h.Binds = append(h.Binds, "/etc:/canary", "certs:/certs")
	doc.Mounts = append(doc.Mounts, bindAt("/etc", "/canary"), volumeAt("certs", "/certs"))

	cfg, host := spec(t, doc, plan)
	wantCfg, wantHost := expected()
	same(t, "Config", cfg, wantCfg)
	same(t, "HostConfig", host, wantHost)
	raw, err := json.Marshal([]any{cfg, host})
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"canary", "com.docker", "/certs", "7480", "/dev/sda"} {
		if strings.Contains(string(raw), leak) {
			t.Errorf("the helper's container holds %q", leak)
		}
	}
}

// launchScene is a server that is about to start a helper: a fake engine, and the server's inspect with its data
// directory and its socket where the plan says, both as this process sees them.
type launchScene struct {
	fake   *dockertest.Fake
	client *dockerx.Client
	plan   selfupdatewire.Plan
	self   container.InspectResponse
	gid    string
}

// newLaunchScene makes the scene with the containers given, which may be none.
func newLaunchScene(t *testing.T, change func(*dockertest.FakeConfig), containers ...dockertest.FakeContainer) *launchScene {
	t.Helper()
	cfg := dockertest.FakeConfig{
		Images: []dockertest.FakeImage{
			{ID: oldImageID, RepoTags: []string{"registry.example/tierplan:0.5.0"}},
			{ID: newImageID, RepoTags: []string{"registry.example/tierplan:0.5.1"}},
		},
		Containers: containers,
	}
	if change != nil {
		change(&cfg)
	}
	s := &launchScene{fake: dockertest.NewFake(t, cfg), plan: testPlan(), self: recorded(t)}
	client, err := dockerx.New(s.fake)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	s.client = client
	s.plan.Server.DataDir, s.plan.Server.SocketPath = t.TempDir(), s.fake.SocketPath()
	mounted(&s.self, []string{"data:" + s.plan.Server.DataDir, s.plan.Server.SocketPath + ":" + s.plan.Server.SocketPath}, nil,
		volumeAt("data", s.plan.Server.DataDir), bindAt(s.plan.Server.SocketPath, s.plan.Server.SocketPath))
	info, err := os.Stat(s.fake.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("the socket has no group to read: %T", info.Sys())
	}
	s.gid = strconv.Itoa(int(st.Gid))
	return s
}

// helperContainer is a container under the helper's name, running unless the state says otherwise.
func helperContainer(state, imageID string, labels map[string]string) dockertest.FakeContainer {
	return dockertest.FakeContainer{
		ID: strings.Repeat("cd", 32), Names: []string{"/" + helperName}, Image: imageID, ImageID: imageID, State: state,
		Labels: labels, Inspect: dockertest.FakeInspect{ImageID: imageID},
	}
}

func helperLabels() map[string]string {
	return map[string]string{scanwire.RoleLabel: updatehelper.Role}
}

func TestStartHelper(t *testing.T) {
	t.Parallel()
	start := func(s *launchScene, t *testing.T) (string, error) {
		return Start(testsupport.Context(t), s.client, s.plan, s.self)
	}
	createLine := "POST /containers/create?name=" + helperName
	theirs := strings.Repeat("cd", 32)

	t.Run("created and started", func(t *testing.T) {
		s := newLaunchScene(t, nil)
		id, err := start(s, t)
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{createLine, "POST /containers/" + id + "/start"}; id == "" || !slices.Equal(s.fake.Writes(), want) {
			t.Errorf("the writes are %q, want %q", s.fake.Writes(), want)
		}
		creates := s.fake.ContainerCreates()
		if len(creates) != 1 {
			t.Fatalf("%d creates", len(creates))
		}
		c := creates[0]
		if len(c.Config.Env) != 3 {
			t.Fatalf("the variables are %q", c.Config.Env)
		}
		if c.Config.Image != oldImageID || !slices.Equal(c.HostConfig.GroupAdd, []string{s.gid}) || c.NetworkingConfig != nil {
			t.Errorf("created from %q with the groups %q and the networking %v", c.Config.Image, c.HostConfig.GroupAdd, c.NetworkingConfig)
		}
		if got := c.Config.Env[0]; got != "DOCKER_HOST=unix://"+s.fake.SocketPath() {
			t.Errorf("the helper is told %q", got)
		}
	})

	t.Run("one that runs is taken over", func(t *testing.T) {
		s := newLaunchScene(t, nil, helperContainer("running", oldImageID, helperLabels()))
		id, err := start(s, t)
		if err != nil || id != theirs || len(s.fake.Writes()) != 0 {
			t.Errorf("id %q, error %v, writes %q", id, err, s.fake.Writes())
		}
	})

	t.Run("one that stands is taken over and started", func(t *testing.T) {
		s := newLaunchScene(t, nil, helperContainer("exited", oldImageID, helperLabels()))
		id, err := start(s, t)
		if want := []string{"POST /containers/" + theirs + "/start"}; err != nil || id != theirs || !slices.Equal(s.fake.Writes(), want) {
			t.Errorf("id %q, error %v, writes %q", id, err, s.fake.Writes())
		}
	})

	for name, c := range map[string]dockertest.FakeContainer{
		"one of another image is an error":  helperContainer("exited", newImageID, helperLabels()),
		"one without the label is an error": helperContainer("running", oldImageID, nil),
	} {
		t.Run(name, func(t *testing.T) {
			s := newLaunchScene(t, nil, c)
			id, err := start(s, t)
			if !errors.Is(err, ErrStranger) || id != "" || len(s.fake.Writes()) != 0 {
				t.Errorf("id %q, error %v, writes %q", id, err, s.fake.Writes())
			}
		})
	}

	t.Run("a failed start removes what was created", func(t *testing.T) {
		s := newLaunchScene(t, func(cfg *dockertest.FakeConfig) {
			cfg.WriteFault = func(_, path string) dockertest.Fault {
				if strings.HasSuffix(path, "/start") {
					return dockertest.FaultStatus(500)
				}
				return dockertest.FaultNone
			}
		})
		id, err := start(s, t)
		if err == nil || id != "" {
			t.Fatalf("id %q, error %v, want an error", id, err)
		}
		writes := s.fake.Writes()
		if len(writes) != 3 || writes[0] != createLine || !strings.HasPrefix(writes[2], "DELETE /containers/") || strings.Contains(writes[2], "force") {
			t.Errorf("the writes are %q, want the create, the start and a removal without force", writes)
		}
		if _, err := s.client.ContainerInspectFull(testsupport.Context(t), helperName); !dockerx.IsNotFound(err) {
			t.Errorf("the container is still there: %v", err)
		}
	})

	t.Run("a start whose answer was lost leaves the helper that runs", func(t *testing.T) {
		s := newLaunchScene(t, func(cfg *dockertest.FakeConfig) {
			cfg.WriteFault = func(_, path string) dockertest.Fault {
				if strings.HasSuffix(path, "/start") {
					return dockertest.FaultAfter
				}
				return dockertest.FaultNone
			}
		})
		id, err := start(s, t)
		if err != nil || id == "" || len(s.fake.Writes()) != 2 {
			t.Errorf("id %q, error %v, writes %q", id, err, s.fake.Writes())
		}
	})
}

// A helper that an earlier update left behind has the socket and this data directory, and its policy starts it again and
// again.
func TestStartRemovesHelpersOfOtherUpdates(t *testing.T) {
	t.Parallel()
	const earlier = "0199b7c2-1111-7000-8000-000000000001"
	other := func(n string, name string, labels map[string]string, volume string) dockertest.FakeContainer {
		return dockertest.FakeContainer{
			ID: strings.Repeat(n, 64), Names: []string{"/" + name}, Image: oldImageID, ImageID: oldImageID, State: "running", Labels: labels,
			Inspect: dockertest.FakeInspect{ImageID: oldImageID, Document: &container.InspectResponse{
				Config: &container.Config{Labels: labels}, HostConfig: &container.HostConfig{},
				Mounts: []container.MountPoint{volumeAt(volume, "/data")},
			}},
		}
	}
	scene := func(t *testing.T, fault func(method, path string) dockertest.Fault) *launchScene {
		t.Helper()
		return newLaunchScene(t, func(cfg *dockertest.FakeConfig) { cfg.WriteFault = fault },
			other("1", updatehelper.NamePrefix+earlier, helperLabels(), "data"),
			// Another TierPlan of the same host may be in the middle of its own update.
			other("2", updatehelper.NamePrefix+"another-tierplan", helperLabels(), "other-data"),
			other("3", updatehelper.NamePrefix+"without-the-label", nil, "data"),
			other("4", "with-the-label-alone", helperLabels(), "data"))
	}
	left := "DELETE /containers/" + strings.Repeat("1", 64) + "?force=1"

	t.Run("before its own is started", func(t *testing.T) {
		s := scene(t, nil)
		id, err := Start(testsupport.Context(t), s.client, s.plan, s.self)
		want := []string{left, "POST /containers/create?name=" + helperName, "POST /containers/" + id + "/start"}
		if err != nil || !slices.Equal(s.fake.Writes(), want) {
			t.Errorf("%v, the writes are %q, want %q", err, s.fake.Writes(), want)
		}
	})
	t.Run("and one that stays does not stop it", func(t *testing.T) {
		s := scene(t, func(method, _ string) dockertest.Fault {
			if method == "DELETE" {
				return dockertest.FaultStatus(500)
			}
			return dockertest.FaultNone
		})
		if id, err := Start(testsupport.Context(t), s.client, s.plan, s.self); err != nil || id == "" {
			t.Errorf("id %q, error %v", id, err)
		}
	})
	// Of a bind further up the helper has the data's folder alone, which is what one that was left has too. A helper of the
	// folder further up is another TierPlan's.
	t.Run("of the data's folder of a bind further up", func(t *testing.T) {
		at := func(n, name string, m container.MountPoint) dockertest.FakeContainer {
			c := other(n, name, helperLabels(), "unused")
			c.Inspect.Document.Mounts = []container.MountPoint{m}
			return c
		}
		s := newLaunchScene(t, nil,
			at("1", updatehelper.NamePrefix+earlier, bindAt("/opt/app/data", "/srv/app/data")),
			at("2", updatehelper.NamePrefix+"another-tierplan", bindAt("/opt/app", "/srv/app")))
		s.plan.Server.DataDir = "/srv/app/data"
		mounted(&s.self, nil, nil, bindAt("/opt/app", "/srv/app"), bindAt(s.plan.Server.SocketPath, s.plan.Server.SocketPath))
		id, err := Start(testsupport.Context(t), s.client, s.plan, s.self)
		want := []string{left, "POST /containers/create?name=" + helperName, "POST /containers/" + id + "/start"}
		if err != nil || !slices.Equal(s.fake.Writes(), want) {
			t.Errorf("%v, the writes are %q, want %q", err, s.fake.Writes(), want)
		}
	})
}
