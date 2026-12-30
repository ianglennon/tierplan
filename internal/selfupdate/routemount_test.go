// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
)

// Newer kernels refuse a bind mount of the host's route file (CVE-2026-99841), so no written command carries it. Only
// that exact source is left out.

func TestRunCommandLeavesRouteMountOut(t *testing.T) {
	const socket = "/var/run/docker.sock:/var/run/docker.sock"
	data := "tp51-rec-run-data:/data"
	for name, c := range map[string]struct {
		edits   []func(object)
		volumes []string
		missing []string
	}{
		"as -v": {
			edits:   []func(object){host("Binds", []string{data, socket, "/proc/1/net/route:/host/route:ro"})},
			volumes: []string{"-v " + data, "-v " + socket},
		},
		"as --mount, with options that -v cannot carry": {
			edits: []func(object){host("Mounts", []any{object{
				"Type": "bind", "Source": "/proc/1/net/route", "Target": "/elsewhere", "ReadOnly": true,
				"BindOptions": object{"Propagation": "rshared", "NonRecursive": true},
			}})},
			volumes: []string{"-v " + data, "-v " + socket},
		},
		"the directory is kept": {
			edits: []func(object){
				host("Binds", []string{data, socket, "/proc/1/net/route:/host/route:ro", "/proc/1/net:/host/net:ro"}),
			},
			volumes: []string{"-v " + data, "-v " + socket, "-v /proc/1/net:/host/net:ro"},
		},
		"the directory as --mount is kept": {
			edits: []func(object){host("Mounts", []any{
				object{"Type": "bind", "Source": "/proc/1/net", "Target": "/host/net", "ReadOnly": true},
			})},
			volumes: []string{"-v " + data, "-v " + socket, "-v /proc/1/net:/host/net:ro"},
		},
		"as -v, the targets listed as volumes": {
			edits: []func(object){
				host("Binds", []string{data, socket, "/proc/1/net/route:/host/route:ro"}),
				config("Volumes", object{"/data": object{}, "/var/run/docker.sock": object{}, "/host/route": object{}}),
			},
			volumes: []string{"-v " + data, "-v " + socket},
		},
		"as --mount, the targets listed as volumes": {
			edits: []func(object){
				host("Mounts", []any{object{"Type": "bind", "Source": "/proc/1/net/route", "Target": "/host/route"}}),
				config("Volumes", object{"/data": object{}, "/var/run/docker.sock": object{}, "/host/route": object{}}),
			},
			volumes: []string{"-v " + data, "-v " + socket},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := built(t, runDocument(t, append(c.edits, noEnv)...), recordedImageConfig(), recordedData())
			if v := lines(got.Command, "-v"); !slices.Equal(v, c.volumes) {
				t.Errorf("volumes %q, want %q", v, c.volumes)
			}
			if got.MissingOptions == nil || len(got.MissingOptions) != 0 || strings.Contains(got.Command, "proc/1/net/route") ||
				strings.Contains(got.Command, guardLine) {
				t.Errorf("missing %q, command:\n%s", got.MissingOptions, got.Command)
			}
		})
	}
}

// A folder of Config.Volumes that nothing fills is still named as missing, beside the mount's target, which is not.
func TestRunCommandNamesAnotherVolumeBesideTheRouteMount(t *testing.T) {
	got := built(t, runDocument(t, noEnv,
		host("Binds", []string{"tp51-rec-run-data:/data", "/proc/1/net/route:/host/route:ro"}),
		config("Volumes", object{"/data": object{}, "/host/route": object{}, "/more": object{}}),
	), recordedImageConfig(), recordedData())
	if !slices.Equal(got.MissingOptions, []string{"--volume"}) {
		t.Errorf("missing %q, command:\n%s", got.MissingOptions, got.Command)
	}
}

// A service made by hand is updated by one command, which also takes the mount off the service.
func TestManualServiceRemovesRouteMount(t *testing.T) {
	mounted := func(source, target string) func(*install) {
		return func(in *install) {
			in.doc.HostConfig.Mounts = append(in.doc.HostConfig.Mounts,
				mount.Mount{Type: mount.TypeBind, Source: source, Target: target, ReadOnly: true})
			in.doc.Mounts = append(in.doc.Mounts,
				container.MountPoint{Type: mount.TypeBind, Source: source, Destination: target})
		}
	}
	update := func(extra ...string) [][]string {
		args := append([]string{"service", "update", "--update-order", "stop-first"}, extra...)
		return [][]string{append(args, "--image", targetImage, handService)}
	}
	for name, c := range map[string]struct {
		changes []func(*install)
		want    [][]string
	}{
		"the route file": {
			[]func(*install){mounted("/proc/1/net/route", "/host/route")}, update("--mount-rm", "/host/route"),
		},
		"at a target with a space": {
			[]func(*install){mounted("/proc/1/net/route", "/host/the route")}, update("--mount-rm", "/host/the route"),
		},
		"the directory": {[]func(*install){mounted("/proc/1/net", "/host/net")}, update()},
	} {
		t.Run(name, func(t *testing.T) {
			m := swarmManual(t, "swarm-service.json", c.changes...)
			if got := callsOf(t, m, StepServiceUpdate); !slices.EqualFunc(got, c.want, slices.Equal) {
				t.Errorf("calls %q, want %q", got, c.want)
			}
		})
	}
}
