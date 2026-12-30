// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfmaint

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
)

const (
	// routeMountSource is the host file that installs up to 0.4.0 bind-mounted into the
	// agent. A kernel with the fix for CVE-2026-99841 refuses a mount of anything below
	// /proc/<pid>/net, so a container that has it does not start: a self-update leaves it
	// out. Only this exact source is dropped. The directory /proc/1/net, which an owner
	// mounts to turn the route check on, and every other mount are carried over.
	routeMountSource = "/proc/1/net/route"

	// routeMountDropped is the one warning of an update that left the mount out.
	routeMountDropped = "self-update: the mount of /proc/1/net/route was left out, because newer kernels refuse it and the agent would not start. " +
		"If a compose or stack file started this agent, delete the mount there too, or the next deploy puts it back. " +
		"If the subnet picker's route check read that file, it is now off (docs/agent.md, Host routes, says how to turn the check on again)"
)

// withoutRouteMount is hc without a bind of routeMountSource, in the Binds form ("src:dst" or
// "src:dst:options") and the Mounts form, and whether there was one. hc itself is not changed:
// it is the old container's inspect result.
func withoutRouteMount(hc *container.HostConfig) (*container.HostConfig, bool) {
	if hc == nil {
		return nil, false
	}
	isBind := func(b string) bool {
		src, _, ok := strings.Cut(b, ":")
		return ok && src == routeMountSource
	}
	isMount := func(m mount.Mount) bool { return m.Type == mount.TypeBind && m.Source == routeMountSource }
	if !slices.ContainsFunc(hc.Binds, isBind) && !slices.ContainsFunc(hc.Mounts, isMount) {
		return hc, false
	}
	out := *hc
	out.Binds = slices.DeleteFunc(slices.Clone(hc.Binds), isBind)
	out.Mounts = slices.DeleteFunc(slices.Clone(hc.Mounts), isMount)
	return &out, true
}

// withoutRouteTarget is volumes, the ones the new agent asks for, without the folders that only the dropped mount
// filled. Some tools list every mount's target in Config.Volumes (Portainer's form, Docker Compose up to 2.13), where
// it does nothing beside the mount and without it makes the engine put an empty volume. old is the old container and
// host what withoutRouteMount left of its HostConfig. volumes itself is not changed: it can be the old container's.
func withoutRouteTarget(volumes map[string]struct{}, old container.InspectResponse, host *container.HostConfig) map[string]struct{} {
	kept := map[string]bool{}
	for _, bind := range host.Binds {
		if _, rest, ok := strings.Cut(bind, ":"); ok {
			target, _, _ := strings.Cut(rest, ":")
			kept[path.Clean(target)] = true
		}
	}
	for _, m := range host.Mounts {
		kept[path.Clean(m.Target)] = true
	}
	for target := range host.Tmpfs {
		kept[path.Clean(target)] = true
	}
	gone := map[string]bool{}
	for _, m := range old.Mounts {
		if m.Type == mount.TypeBind && m.Source == routeMountSource {
			gone[path.Clean(m.Destination)] = true
		} else {
			kept[path.Clean(m.Destination)] = true
		}
	}
	for _, bind := range old.HostConfig.Binds {
		if source, rest, ok := strings.Cut(bind, ":"); ok && source == routeMountSource {
			target, _, _ := strings.Cut(rest, ":")
			gone[path.Clean(target)] = true
		}
	}
	for _, m := range old.HostConfig.Mounts {
		if m.Type == mount.TypeBind && m.Source == routeMountSource {
			gone[path.Clean(m.Target)] = true
		}
	}
	out := maps.Clone(volumes)
	maps.DeleteFunc(out, func(dir string, _ struct{}) bool { return gone[path.Clean(dir)] && !kept[path.Clean(dir)] })
	if len(out) == 0 {
		return nil
	}
	return out
}

// dropServiceRouteMount takes the bind of routeMountSource out of a service spec's
// TaskTemplate.ContainerSpec.Mounts and says whether there was one. A spec without one comes
// back as it was given. The other mounts keep the engine's own bytes, as the rest of the spec
// does (see patchServiceImage).
func dropServiceRouteMount(spec json.RawMessage) (json.RawMessage, bool, error) {
	path := []string{"TaskTemplate", "ContainerSpec", "Mounts"}
	cur := spec
	for _, key := range path {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(cur, &obj); err != nil {
			return nil, false, fmt.Errorf("read the service's mounts: %w", err)
		}
		next, ok := obj[key]
		if !ok {
			return spec, false, nil
		}
		cur = next
	}
	var mounts []json.RawMessage
	if err := json.Unmarshal(cur, &mounts); err != nil {
		return nil, false, fmt.Errorf("read the service's mounts: %w", err)
	}
	kept := make([][]byte, 0, len(mounts))
	for _, raw := range mounts {
		var m struct{ Type, Source string }
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, false, fmt.Errorf("read a mount of the service: %w", err)
		}
		if m.Type != string(mount.TypeBind) || m.Source != routeMountSource {
			kept = append(kept, raw)
		}
	}
	if len(kept) == len(mounts) {
		return spec, false, nil
	}
	list := append(append([]byte{'['}, bytes.Join(kept, []byte{','})...), ']')
	out, err := setPath(spec, path, list)
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}
