// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package routemount is the one rule of the self-update about the mount of the host's route file (the agent, another
// module, has its own copy). Installs up to 0.4.0 bind-mounted the file into the server. A kernel with the fix for
// CVE-2026-99841 refuses a mount of anything below /proc/<pid>/net, so a container that has it does not start: a
// self-update leaves it out. Only a bind of exactly Source is dropped, whatever its target. The directory /proc/1/net,
// which an owner mounts to turn the route check on, and every other mount are carried over.
package routemount

import (
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
)

// Source is the host file whose mount is left out.
const Source = "/proc/1/net/route"

// Warning is the one warning of an update that left the mount out.
const Warning = "the mount of /proc/1/net/route was left out, because newer kernels refuse it and the server would not start. " +
	"If a compose or stack file started this server, delete the mount there too, or the next deploy puts it back. " +
	"If the subnet picker's route check read that file, it is now off (docs/agent.md, Host routes, says how to turn it on again)"

// Is says whether a mount of the type kind from source is that mount.
func Is(kind mount.Type, source string) bool { return kind == mount.TypeBind && source == Source }

// isBind is Is for an entry of HostConfig.Binds, "source:target" or "source:target:options".
func isBind(bind string) bool {
	source, _, ok := strings.Cut(bind, ":")
	return ok && source == Source
}

// Without is doc, the engine's inspect answer of a container, without the mount: in HostConfig.Binds, HostConfig.Mounts
// and Mounts, and its target in Config.Volumes. It says whether the container was asked for it. One that has it only by
// --volumes-from was not, and comes back as it is. doc itself is not changed.
func Without(doc container.InspectResponse) (container.InspectResponse, bool) {
	if doc.HostConfig == nil {
		return doc, false
	}
	isMount := func(m mount.Mount) bool { return Is(m.Type, m.Source) }
	if !slices.ContainsFunc(doc.HostConfig.Binds, isBind) && !slices.ContainsFunc(doc.HostConfig.Mounts, isMount) {
		return doc, false
	}
	targets := emptied(doc)
	host := *doc.HostConfig
	host.Binds = slices.DeleteFunc(slices.Clone(host.Binds), isBind)
	host.Mounts = slices.DeleteFunc(slices.Clone(host.Mounts), isMount)
	doc.HostConfig = &host
	doc.Mounts = slices.DeleteFunc(slices.Clone(doc.Mounts), func(m container.MountPoint) bool { return Is(m.Type, m.Source) })
	if doc.Config != nil {
		config := *doc.Config
		config.Volumes = maps.Clone(config.Volumes)
		maps.DeleteFunc(config.Volumes, func(dir string, _ struct{}) bool { return targets[path.Clean(dir)] })
		doc.Config = &config
	}
	return doc, true
}

// emptied are the folders that have nothing mounted once the mount is gone. Some tools list every mount's target in
// Config.Volumes (Portainer's form, Docker Compose up to 2.13), where it does nothing beside the mount and without it
// makes the engine put an empty volume. A VOLUME of the new image at such a folder comes from the image, as any does.
func emptied(doc container.InspectResponse) map[string]bool {
	gone, kept := map[string]bool{}, map[string]bool{}
	note := func(route bool, target string) {
		if route {
			gone[path.Clean(target)] = true
		} else {
			kept[path.Clean(target)] = true
		}
	}
	for _, bind := range doc.HostConfig.Binds {
		if _, rest, ok := strings.Cut(bind, ":"); ok {
			target, _, _ := strings.Cut(rest, ":")
			note(isBind(bind), target)
		}
	}
	for _, m := range doc.HostConfig.Mounts {
		note(Is(m.Type, m.Source), m.Target)
	}
	for _, m := range doc.Mounts {
		note(Is(m.Type, m.Source), m.Destination)
	}
	for target := range doc.HostConfig.Tmpfs {
		note(false, target)
	}
	maps.DeleteFunc(gone, func(dir string, _ bool) bool { return kept[dir] })
	return gone
}
