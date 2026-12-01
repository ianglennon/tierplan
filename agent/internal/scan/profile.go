// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"fmt"
	"slices"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/ianglennon/tierplan/proto/scanwire"
)

// ProfileError names the isolation field of the scanner container that read back
// wrong. The agent never scans in a container that returns one (SC2, D-14).
type ProfileError struct {
	Field string
	Got   string
	Want  string
}

func (e *ProfileError) Error() string {
	return fmt.Sprintf("scanner container %s is %s, want %s", e.Field, e.Got, e.Want)
}

func bad(field string, got, want any) error {
	return &ProfileError{Field: field, Got: fmt.Sprint(got), Want: fmt.Sprint(want)}
}

// checkProfile reads an inspected container back against the profile the agent
// asked for and returns a *ProfileError for the first field that differs. It runs
// after every create and before every reuse: what the engine reports, not what the
// agent sent, decides whether the container is trusted. imageID is the ID of the
// inspected pinned image.
func checkProfile(in container.InspectResponse, want ContainerSpec, imageID string) error {
	if in.HostConfig == nil || in.Config == nil {
		return bad("HostConfig", "missing", "present")
	}
	hc := in.HostConfig

	if in.Image != imageID {
		return bad("Image", in.Image, imageID)
	}
	if in.Config.User != scannerUser {
		return bad("Config.User", in.Config.User, scannerUser)
	}
	if hc.NetworkMode != "none" {
		return bad("HostConfig.NetworkMode", hc.NetworkMode, "none")
	}
	if !hc.ReadonlyRootfs {
		return bad("HostConfig.ReadonlyRootfs", false, true)
	}
	if len(hc.CapDrop) != 1 || !strings.EqualFold(hc.CapDrop[0], "ALL") {
		return bad("HostConfig.CapDrop", hc.CapDrop, "[ALL]")
	}
	if len(hc.CapAdd) != 0 {
		return bad("HostConfig.CapAdd", hc.CapAdd, "[]")
	}
	if !slices.ContainsFunc(hc.SecurityOpt, func(o string) bool {
		return o == noNewPrivs || o == noNewPrivs+":true"
	}) {
		return bad("HostConfig.SecurityOpt", hc.SecurityOpt, noNewPrivs)
	}
	if hc.Privileged {
		return bad("HostConfig.Privileged", true, false)
	}
	if hc.PidMode.IsHost() {
		return bad("HostConfig.PidMode", hc.PidMode, "not host")
	}
	if hc.IpcMode.IsHost() {
		return bad("HostConfig.IpcMode", hc.IpcMode, "not host")
	}
	if hc.UsernsMode.IsHost() {
		return bad("HostConfig.UsernsMode", hc.UsernsMode, "not host")
	}
	if len(hc.Devices) != 0 {
		return bad("HostConfig.Devices", len(hc.Devices), 0)
	}
	if len(hc.Binds) != 0 {
		return bad("HostConfig.Binds", hc.Binds, "[]")
	}
	if err := checkMounts(in); err != nil {
		return err
	}
	if _, ok := hc.Tmpfs[scannerHome]; !ok {
		return bad("HostConfig.Tmpfs", hc.Tmpfs, scannerHome+" tmpfs")
	}
	wantHC := want.HostConfig
	if hc.Memory != wantHC.Memory {
		return bad("HostConfig.Memory", hc.Memory, wantHC.Memory)
	}
	if hc.MemorySwap != wantHC.Memory {
		return bad("HostConfig.MemorySwap", hc.MemorySwap, wantHC.Memory)
	}
	if hc.PidsLimit == nil || *hc.PidsLimit != PidsLimit {
		got := "unset"
		if hc.PidsLimit != nil {
			got = fmt.Sprint(*hc.PidsLimit)
		}
		return bad("HostConfig.PidsLimit", got, PidsLimit)
	}
	if hc.NanoCPUs != wantHC.NanoCPUs {
		return bad("HostConfig.NanoCPUs", hc.NanoCPUs, wantHC.NanoCPUs)
	}
	if hc.CPUShares != CPUShares {
		return bad("HostConfig.CPUShares", hc.CPUShares, CPUShares)
	}
	if hc.BlkioWeight != BlkioWeight {
		return bad("HostConfig.BlkioWeight", hc.BlkioWeight, BlkioWeight)
	}
	return nil
}

// checkMounts requires the one scanner volume at /data and nothing else: no bind,
// no other volume, and nothing that names the Docker socket, in either what the
// agent asked for (HostConfig.Mounts) or what the engine mounted (Mounts).
func checkMounts(in container.InspectResponse) error {
	for _, m := range in.HostConfig.Mounts {
		if namesSocket(m.Source) || namesSocket(m.Target) {
			return bad("Mounts", m.Source+" -> "+m.Target, "no Docker socket")
		}
	}
	for _, m := range in.Mounts {
		if namesSocket(m.Source) || namesSocket(m.Name) || namesSocket(m.Destination) {
			return bad("Mounts", m.Source+" -> "+m.Destination, "no Docker socket")
		}
	}
	if len(in.Mounts) != 1 {
		return bad("Mounts", fmt.Sprintf("%d mounts", len(in.Mounts)), "exactly the scanner volume")
	}
	m := in.Mounts[0]
	if m.Type != mount.TypeVolume || m.Name != scanwire.VolumeName || m.Destination != scannerData {
		return bad("Mounts", fmt.Sprintf("%s %q at %s", m.Type, m.Name, m.Destination),
			fmt.Sprintf("volume %q at %s", scanwire.VolumeName, scannerData))
	}
	return nil
}

func namesSocket(s string) bool { return strings.Contains(s, "docker.sock") }
