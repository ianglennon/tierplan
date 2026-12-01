// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"errors"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/ianglennon/tierplan/proto/testsupport"
)

// matchingInspect is what an honest engine answers for a container created from
// the agent's own spec.
func matchingInspect(t *testing.T) (container.InspectResponse, ContainerSpec, string) {
	t.Helper()
	eng := newFakeEngine()
	eng.images[testRef] = pinnedImage()
	eff := testLimits(t)
	spec := containerSpec(testRef, eff)
	id := eng.seed(spec, true)
	in, err := eng.ContainerInspect(testsupport.Context(t), id)
	if err != nil {
		t.Fatalf("ContainerInspect: %v", err)
	}
	return in, spec, pinnedImage().ID
}

func TestProfileReadBackAcceptsTheAgentsOwnContainer(t *testing.T) {
	in, spec, imageID := matchingInspect(t)
	if err := checkProfile(in, spec, imageID); err != nil {
		t.Fatalf("checkProfile on an honest inspect: %v", err)
	}
}

func TestProfileReadBackAcceptsEngineSpellings(t *testing.T) {
	in, spec, imageID := matchingInspect(t)
	in.HostConfig.CapDrop = []string{"all"}
	in.HostConfig.SecurityOpt = []string{"no-new-privileges:true"}
	if err := checkProfile(in, spec, imageID); err != nil {
		t.Fatalf("checkProfile on the engine's spellings: %v", err)
	}
}

func TestProfileReadBackRefuses(t *testing.T) {
	two := int64(2)
	for _, tc := range []struct {
		name  string
		field string
		mut   func(*container.InspectResponse)
	}{
		{"another image", "Image", func(in *container.InspectResponse) { in.Image = "sha256:other" }},
		{"root user", "Config.User", func(in *container.InspectResponse) { in.Config.User = "0:0" }},
		{"no user", "Config.User", func(in *container.InspectResponse) { in.Config.User = "" }},
		{"bridge network", "HostConfig.NetworkMode", func(in *container.InspectResponse) { in.HostConfig.NetworkMode = "bridge" }},
		{"host network", "HostConfig.NetworkMode", func(in *container.InspectResponse) { in.HostConfig.NetworkMode = "host" }},
		{"writable root", "HostConfig.ReadonlyRootfs", func(in *container.InspectResponse) { in.HostConfig.ReadonlyRootfs = false }},
		{"no cap drop", "HostConfig.CapDrop", func(in *container.InspectResponse) { in.HostConfig.CapDrop = nil }},
		{"partial cap drop", "HostConfig.CapDrop", func(in *container.InspectResponse) { in.HostConfig.CapDrop = []string{"NET_RAW"} }},
		{"cap added", "HostConfig.CapAdd", func(in *container.InspectResponse) { in.HostConfig.CapAdd = []string{"SYS_ADMIN"} }},
		{"no no-new-privileges", "HostConfig.SecurityOpt", func(in *container.InspectResponse) { in.HostConfig.SecurityOpt = nil }},
		{"privileged", "HostConfig.Privileged", func(in *container.InspectResponse) { in.HostConfig.Privileged = true }},
		{"host pid", "HostConfig.PidMode", func(in *container.InspectResponse) { in.HostConfig.PidMode = "host" }},
		{"host ipc", "HostConfig.IpcMode", func(in *container.InspectResponse) { in.HostConfig.IpcMode = "host" }},
		{"host user namespace", "HostConfig.UsernsMode", func(in *container.InspectResponse) { in.HostConfig.UsernsMode = "host" }},
		{"a device", "HostConfig.Devices", func(in *container.InspectResponse) {
			in.HostConfig.Devices = []container.DeviceMapping{{PathOnHost: "/dev/fuse", PathInContainer: "/dev/fuse"}}
		}},
		{"a bind", "HostConfig.Binds", func(in *container.InspectResponse) { in.HostConfig.Binds = []string{"/srv:/srv"} }},
		{"the Docker socket as a bind mount", "Mounts", func(in *container.InspectResponse) {
			in.Mounts = append(in.Mounts, container.MountPoint{Type: mount.TypeBind, Source: "/var/run/docker.sock", Destination: "/var/run/docker.sock"})
		}},
		{"the Docker socket asked for in HostConfig.Mounts", "Mounts", func(in *container.InspectResponse) {
			in.HostConfig.Mounts = append(in.HostConfig.Mounts, mount.Mount{Type: mount.TypeBind, Source: "/run/docker.sock", Target: "/s"})
		}},
		{"no mount", "Mounts", func(in *container.InspectResponse) { in.Mounts = nil }},
		{"a second mount", "Mounts", func(in *container.InspectResponse) {
			in.Mounts = append(in.Mounts, container.MountPoint{Type: mount.TypeVolume, Name: "other", Destination: "/other"})
		}},
		{"a bind where the volume is", "Mounts", func(in *container.InspectResponse) { in.Mounts[0].Type = mount.TypeBind }},
		{"another volume", "Mounts", func(in *container.InspectResponse) { in.Mounts[0].Name = "other" }},
		{"the volume at another path", "Mounts", func(in *container.InspectResponse) { in.Mounts[0].Destination = "/mnt" }},
		{"no home tmpfs", "HostConfig.Tmpfs", func(in *container.InspectResponse) { in.HostConfig.Tmpfs = nil }},
		{"more memory", "HostConfig.Memory", func(in *container.InspectResponse) { in.HostConfig.Memory *= 2 }},
		{"unlimited memory", "HostConfig.Memory", func(in *container.InspectResponse) { in.HostConfig.Memory = 0 }},
		{"swap above memory", "HostConfig.MemorySwap", func(in *container.InspectResponse) { in.HostConfig.MemorySwap = -1 }},
		{"no pids limit", "HostConfig.PidsLimit", func(in *container.InspectResponse) { in.HostConfig.PidsLimit = nil }},
		{"another pids limit", "HostConfig.PidsLimit", func(in *container.InspectResponse) { in.HostConfig.PidsLimit = &two }},
		{"more CPU", "HostConfig.NanoCPUs", func(in *container.InspectResponse) { in.HostConfig.NanoCPUs *= 2 }},
		{"another CPU weight", "HostConfig.CPUShares", func(in *container.InspectResponse) { in.HostConfig.CPUShares = 1024 }},
		{"another I/O weight", "HostConfig.BlkioWeight", func(in *container.InspectResponse) { in.HostConfig.BlkioWeight = 100 }},
		{"no host config", "HostConfig", func(in *container.InspectResponse) { in.HostConfig = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, spec, imageID := matchingInspect(t)
			tc.mut(&in)
			err := checkProfile(in, spec, imageID)
			var pe *ProfileError
			if !errors.As(err, &pe) {
				t.Fatalf("checkProfile = %v, want a *ProfileError", err)
			}
			if pe.Field != tc.field {
				t.Errorf("Field = %q, want %q (%v)", pe.Field, tc.field, pe)
			}
		})
	}
}
