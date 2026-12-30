// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package routemount_test

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/ianglennon/tierplan/internal/selfupdate/routemount"
)

// Portainer's create form and Docker Compose up to 2.13 list the target of every mount in Config.Volumes. An entry
// left behind without its mount makes the engine put an empty volume there.
func TestWithoutDropsTheTargetFromVolumes(t *testing.T) {
	const route = routemount.Source
	volumes := func(dirs ...string) map[string]struct{} {
		out := map[string]struct{}{}
		for _, d := range dirs {
			out[d] = struct{}{}
		}
		return out
	}
	point := func(source, target string) container.MountPoint {
		return container.MountPoint{Type: mount.TypeBind, Source: source, Destination: target}
	}
	bind := func(source, target string) mount.Mount {
		return mount.Mount{Type: mount.TypeBind, Source: source, Target: target}
	}
	for name, c := range map[string]struct {
		host   container.HostConfig
		points []container.MountPoint
		listed []string
		want   []string
	}{
		"as -v": {
			host:   container.HostConfig{Binds: []string{"tierplan-data:/data", route + ":/host/route:ro"}},
			points: []container.MountPoint{point(route, "/host/route")},
			listed: []string{"/data", "/host/route", "/other"},
			want:   []string{"/data", "/other"},
		},
		"as --mount": {
			host:   container.HostConfig{Mounts: []mount.Mount{bind(route, "/host/route"), bind("/srv", "/srv")}},
			points: []container.MountPoint{point(route, "/host/route"), point("/srv", "/srv")},
			listed: []string{"/host/route", "/srv"},
			want:   []string{"/srv"},
		},
		"a target that is written another way": {
			host:   container.HostConfig{Binds: []string{route + ":/host//route/"}},
			listed: []string{"/host/route"},
			want:   []string{},
		},
		"the route file at two places": {
			host:   container.HostConfig{Binds: []string{route + ":/a"}, Mounts: []mount.Mount{bind(route, "/b")}},
			listed: []string{"/a", "/b"},
			want:   []string{},
		},
		"the target has a kept bind": {
			host:   container.HostConfig{Binds: []string{route + ":/host/route", "/srv/routes:/host/route"}},
			listed: []string{"/host/route"},
			want:   []string{"/host/route"},
		},
		"the target has a kept --mount": {
			host:   container.HostConfig{Binds: []string{route + ":/host/route"}, Mounts: []mount.Mount{bind("/srv/routes", "/host/route")}},
			listed: []string{"/host/route"},
			want:   []string{"/host/route"},
		},
		"the target has a kept tmpfs": {
			host:   container.HostConfig{Binds: []string{route + ":/host/route"}, Tmpfs: map[string]string{"/host/route": ""}},
			listed: []string{"/host/route"},
			want:   []string{"/host/route"},
		},
		"the target has a volume of another container": {
			host:   container.HostConfig{Binds: []string{route + ":/host/route"}},
			points: []container.MountPoint{{Type: mount.TypeVolume, Name: "theirs", Destination: "/host/route"}},
			listed: []string{"/host/route"},
			want:   []string{"/host/route"},
		},
		"the directory": {
			host:   container.HostConfig{Binds: []string{"/proc/1/net:/host/net"}},
			points: []container.MountPoint{point("/proc/1/net", "/host/net")},
			listed: []string{"/host/net"},
			want:   []string{"/host/net"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			doc := container.InspectResponse{
				Config: &container.Config{Volumes: volumes(c.listed...)}, HostConfig: &c.host, Mounts: c.points,
			}
			before, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := routemount.Without(doc)
			if kept := slices.Sorted(maps.Keys(got.Config.Volumes)); !slices.Equal(kept, c.want) {
				t.Errorf("volumes %q, want %q", kept, c.want)
			}
			after, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			if string(after) != string(before) {
				t.Errorf("the document was changed:\n%s\n%s", before, after)
			}
		})
	}
}
