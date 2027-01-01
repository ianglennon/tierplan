// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfmaint

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
)

// Installs up to 0.4.0 mounted the host's /proc/1/net/route into the agent. A kernel with the
// fix for CVE-2026-99841 refuses that mount, so an agent that updates itself leaves it out, and
// touches nothing else in the mounts.

// routeWarnings are the warnings in log that speak of the route mount.
func routeWarnings(log string) []string {
	var out []string
	for _, line := range strings.Split(log, "\n") {
		if strings.Contains(line, "level=WARN") && strings.Contains(line, "/proc/1/net/route") {
			out = append(out, line)
		}
	}
	return out
}

func checkRouteWarning(t *testing.T, log string, dropped bool) {
	t.Helper()
	got := routeWarnings(log)
	if !dropped {
		if len(got) != 0 {
			t.Errorf("a warning about the route mount although none was dropped: %v", got)
		}
		return
	}
	if len(got) != 1 {
		t.Fatalf("want one warning about the dropped route mount, got %v in:\n%s", got, log)
	}
	if !strings.Contains(got[0], "docs/agent.md") || !strings.Contains(got[0], "Host routes") {
		t.Errorf("the warning does not name the doc section: %s", got[0])
	}
	// A compose or stack file that still holds the line puts the mount back.
	if !strings.Contains(got[0], "compose or stack file") {
		t.Errorf("the warning does not say to edit the compose or stack file: %s", got[0])
	}
}

const (
	sockBind  = sockPath + ":" + sockPath
	stateBind = "tierplan-agent:" + stateDir
)

var sockMount = mount.Mount{Type: mount.TypeBind, Source: sockPath, Target: sockPath}

func bindMount(src, dst string) mount.Mount {
	return mount.Mount{Type: mount.TypeBind, Source: src, Target: dst, ReadOnly: true}
}

// routeMountCases are the ways a standalone agent can have something mounted that the drop
// must, or must not, take out.
var routeMountCases = []struct {
	name       string
	binds      []string
	mounts     []mount.Mount
	wantBinds  []string
	wantMounts []mount.Mount
}{
	{
		name:      "the route file as the install mounted it",
		binds:     []string{sockBind, stateBind, "/proc/1/net/route:/host/route:ro"},
		wantBinds: []string{sockBind, stateBind},
	},
	{
		name:      "the route file without options",
		binds:     []string{"/proc/1/net/route:/host/route", sockBind, stateBind},
		wantBinds: []string{sockBind, stateBind},
	},
	{
		name:      "the route file at another place, with two options",
		binds:     []string{sockBind, "/proc/1/net/route:/mnt/route:ro,z", stateBind},
		wantBinds: []string{sockBind, stateBind},
	},
	{
		name:       "the route file in the mounts form",
		binds:      []string{stateBind},
		mounts:     []mount.Mount{sockMount, bindMount("/proc/1/net/route", "/host/route")},
		wantBinds:  []string{stateBind},
		wantMounts: []mount.Mount{sockMount},
	},
	{
		name:      "the directory",
		binds:     []string{sockBind, stateBind, "/proc/1/net:/host/net:ro"},
		wantBinds: []string{sockBind, stateBind, "/proc/1/net:/host/net:ro"},
	},
	{
		name:       "the directory in the mounts form",
		binds:      []string{stateBind},
		mounts:     []mount.Mount{sockMount, bindMount("/proc/1/net", "/host/net")},
		wantBinds:  []string{stateBind},
		wantMounts: []mount.Mount{sockMount, bindMount("/proc/1/net", "/host/net")},
	},
	{
		name:      "another file at the old place",
		binds:     []string{sockBind, stateBind, "/srv/routes:/host/route:ro"},
		wantBinds: []string{sockBind, stateBind, "/srv/routes:/host/route:ro"},
	},
	{
		name:      "a source that only starts like the route file",
		binds:     []string{sockBind, stateBind, "/proc/1/net/route_cache:/host/route:ro"},
		wantBinds: []string{sockBind, stateBind, "/proc/1/net/route_cache:/host/route:ro"},
	},
	{
		name:      "nothing to drop",
		binds:     []string{sockBind, stateBind},
		wantBinds: []string{sockBind, stateBind},
	},
}

func TestRecreateDropsTheRouteFileMountAndNothingElse(t *testing.T) {
	for _, tc := range routeMountCases {
		t.Run(tc.name, func(t *testing.T) {
			f, r, _ := recreateFixture(t, true, testsupport.Deadline)
			var log bytes.Buffer
			r.log = slog.New(slog.NewTextHandler(&log, nil))
			hc := f.containers[oldLong].HostConfig
			hc.Binds, hc.Mounts = slices.Clone(tc.binds), slices.Clone(tc.mounts)

			if err := r.run(context.Background()); err != nil {
				t.Fatalf("recreate failed: %v", err)
			}
			got := f.creates[0].Req.HostConfig
			if !reflect.DeepEqual(got.Binds, tc.wantBinds) {
				t.Errorf("binds = %q, want %q", got.Binds, tc.wantBinds)
			}
			if !reflect.DeepEqual(got.Mounts, tc.wantMounts) {
				t.Errorf("mounts = %+v, want %+v", got.Mounts, tc.wantMounts)
			}
			if got.RestartPolicy.Name != container.RestartPolicyUnlessStopped || !got.ReadonlyRootfs {
				t.Errorf("the rest of the HostConfig was not carried over: %+v", got)
			}
			dropped := len(tc.binds)+len(tc.mounts) != len(tc.wantBinds)+len(tc.wantMounts)
			checkRouteWarning(t, log.String(), dropped)
		})
	}
}

// Portainer's create form and Docker Compose up to 2.13 list the target of every mount in Config.Volumes. Left there
// without its mount, the entry makes the engine put an empty volume at the target.
func TestRecreateAsksForNoVolumeAtTheRouteMountsTarget(t *testing.T) {
	const target = "/host/route"
	for _, tc := range []struct {
		name    string
		binds   []string
		mounts  []mount.Mount
		noImage bool
		want    []string
	}{
		{name: "as -v", binds: []string{sockBind, stateBind, "/proc/1/net/route:/host/route:ro"}, want: []string{sockPath}},
		{
			name:  "in the mounts form",
			binds: []string{stateBind}, mounts: []mount.Mount{sockMount, bindMount("/proc/1/net/route", target)},
			want: []string{sockPath},
		},
		{
			// Without the old image every declared volume is carried over, the route mount's target excepted.
			name: "the old image is gone", binds: []string{sockBind, stateBind, "/proc/1/net/route:/host//route/"}, noImage: true,
			want: []string{stateDir, sockPath},
		},
		{
			name:   "something else is mounted at the target",
			binds:  []string{sockBind, stateBind, "/proc/1/net/route:/host/route"},
			mounts: []mount.Mount{bindMount("/srv/routes", target)},
			want:   []string{target, sockPath},
		},
		{name: "the directory", binds: []string{sockBind, stateBind, "/proc/1/net:/host/route"}, want: []string{target, sockPath}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r, _ := recreateFixture(t, true, testsupport.Deadline)
			old := f.containers[oldLong]
			old.HostConfig.Binds, old.HostConfig.Mounts = slices.Clone(tc.binds), slices.Clone(tc.mounts)
			old.Config.Volumes = map[string]struct{}{stateDir: {}, sockPath: {}, target: {}}
			if tc.noImage {
				delete(f.images, "sha256:old")
			}
			listed := maps.Clone(old.Config.Volumes)

			if err := r.run(context.Background()); err != nil {
				t.Fatalf("recreate failed: %v", err)
			}
			got := slices.Sorted(maps.Keys(f.creates[0].Req.Volumes))
			if want := slices.Sorted(slices.Values(tc.want)); !slices.Equal(got, want) {
				t.Errorf("volumes = %q, want %q", got, want)
			}
			if !maps.Equal(old.Config.Volumes, listed) {
				t.Errorf("the old container's volumes were changed: %v", old.Config.Volumes)
			}
		})
	}
}

// The old container's inspect result is what a rollback and the log speak of: the drop copies.
func TestBuildCreateLeavesTheOldContainersInspectResultAlone(t *testing.T) {
	_, r, _ := recreateFixture(t, true, testsupport.Deadline)
	binds := []string{sockBind, "/proc/1/net/route:/host/route:ro", stateBind}
	mounts := []mount.Mount{bindMount("/proc/1/net/route", "/host/other"), sockMount}
	old := container.InspectResponse{
		ID:         oldLong,
		Config:     &container.Config{Image: ownImage},
		HostConfig: &container.HostConfig{Binds: slices.Clone(binds), Mounts: slices.Clone(mounts)},
	}

	spec := r.buildCreate(context.Background(), nil, old, newImage)

	if !reflect.DeepEqual(old.HostConfig.Binds, binds) || !reflect.DeepEqual(old.HostConfig.Mounts, mounts) {
		t.Errorf("the inspect result was changed: binds %q mounts %+v", old.HostConfig.Binds, old.HostConfig.Mounts)
	}
	if want := []string{sockBind, stateBind}; !reflect.DeepEqual(spec.host.Binds, want) {
		t.Errorf("binds = %q, want %q", spec.host.Binds, want)
	}
	if want := []mount.Mount{sockMount}; !reflect.DeepEqual(spec.host.Mounts, want) {
		t.Errorf("mounts = %+v, want %+v", spec.host.Mounts, want)
	}
}

// A failed update puts the old container back as it was, its mount included, and does not
// claim to have removed anything.
func TestARolledBackUpdateSaysNothingAboutTheRouteMount(t *testing.T) {
	f, r, _ := recreateFixture(t, false, 150*time.Millisecond)
	var log bytes.Buffer
	r.log = slog.New(slog.NewTextHandler(&log, nil))
	binds := []string{sockBind, stateBind, "/proc/1/net/route:/host/route:ro"}
	f.containers[oldLong].HostConfig.Binds = slices.Clone(binds)

	if err := r.run(context.Background()); !errors.Is(err, ErrRolledBack) {
		t.Fatalf("want ErrRolledBack, got %v", err)
	}
	assertRolledBack(t, f)
	if got := f.containers[oldLong].HostConfig.Binds; !reflect.DeepEqual(got, binds) {
		t.Errorf("the old container's binds = %q, want %q", got, binds)
	}
	checkRouteWarning(t, log.String(), false)
}

// swarmMounts is a service whose mounts are the list, with fields no client of this version
// knows, which must come through as the engine wrote them.
func swarmMounts(mounts string) string {
	return `{"ID":"svc1","Version":{"Index":7},"Spec":{"Name":"tierplan-agent","TaskTemplate":{"ContainerSpec":{` +
		`"Image":"` + ownImage + `","Mounts":` + mounts + `,"ReadOnly":true}},"Mode":{"Global":{}}}}`
}

func TestSwarmUpdateDropsTheRouteFileMountAndNothingElse(t *testing.T) {
	const (
		sock  = `{"Type":"bind","Source":"/var/run/docker.sock","Target":"/var/run/docker.sock","FutureMountField":12345678901234567890123}`
		state = `{"Type":"volume","Source":"tierplan-agent","Target":"/var/lib/tierplan-agent"}`
		route = `{"Type":"bind","Source":"/proc/1/net/route","Target":"/host/route","ReadOnly":true}`
		moved = `{"Type":"bind","Source":"/proc/1/net/route","Target":"/mnt/route"}`
		dir   = `{"Type":"bind","Source":"/proc/1/net","Target":"/host/net","ReadOnly":true}`
		other = `{"Type":"bind","Source":"/srv/routes","Target":"/host/route","ReadOnly":true}`
		vol   = `{"Type":"volume","Source":"/proc/1/net/route","Target":"/x"}`
	)
	list := func(m ...string) string { return "[" + strings.Join(m, ",") + "]" }
	for _, tc := range []struct{ name, mounts, want string }{
		{"the route file", list(sock, route, state), list(sock, state)},
		{"the route file at another place", list(moved, sock, state), list(sock, state)},
		{"the route file twice", list(route, moved), `[]`},
		{"the directory", list(sock, state, dir), list(sock, state, dir)},
		{"another file at the old place", list(sock, state, other), list(sock, state, other)},
		{"a volume of that name", list(sock, vol), list(sock, vol)},
		{"nothing to drop", list(sock, state), list(sock, state)},
		{"no mounts", `null`, `null`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log bytes.Buffer
			f, m := swarmFixture(t, func(c *Config) { c.Log = slog.New(slog.NewTextHandler(&log, nil)) })
			f.service = swarmMounts(tc.mounts)

			res := m.Update(context.Background(), wire.Update{T: wire.TypeUpdate, Image: newImage})
			if !res.OK {
				t.Fatalf("the update was refused: %+v", res)
			}
			if len(f.servicePosts) != 1 {
				t.Fatalf("want one service update, got %d", len(f.servicePosts))
			}
			body := string(f.servicePosts[0].Body)
			if want := `"Mounts":` + tc.want + `,`; !strings.Contains(body, want) {
				t.Errorf("the posted spec lacks %s:\n%s", want, body)
			}
			// Only the image, the dropped mount and the way back on a failure differ from the inspected spec.
			want := sub(t, decodeNumbers(t, []byte(swarmMounts(tc.want))), "Spec")
			want["UpdateConfig"] = map[string]any{"FailureAction": "rollback", "Parallelism": json.Number("1")}
			sub(t, want, "TaskTemplate", "ContainerSpec")["Image"] = newImage
			if got := decodeNumbers(t, f.servicePosts[0].Body); !reflect.DeepEqual(got, want) {
				t.Errorf("posted %s, want %v", body, want)
			}
			checkRouteWarning(t, log.String(), tc.mounts != tc.want)
		})
	}
}

func TestASwarmUpdateThatFailsSaysNothingAboutTheRouteMount(t *testing.T) {
	var log bytes.Buffer
	f, m := swarmFixture(t, func(c *Config) { c.Log = slog.New(slog.NewTextHandler(&log, nil)) })
	f.service = swarmMounts(`[{"Type":"bind","Source":"/proc/1/net/route","Target":"/host/route"}]`)
	f.serviceErr = 500

	if res := m.Update(context.Background(), wire.Update{T: wire.TypeUpdate, Image: newImage}); res.OK {
		t.Fatal("the update was reported as started")
	}
	checkRouteWarning(t, log.String(), false)
}
