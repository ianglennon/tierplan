// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package routemount is the one rule of the self-update about the mount of the host's route file (the agent, another
// module, has its own copy). Installs up to 0.4.0 bind-mounted the file into the server. A kernel with the fix for
// CVE-2026-99841 refuses a mount of anything below /proc/<pid>/net, so a container that has it does not start: a
// self-update leaves it out. Only a bind of exactly Source is dropped, whatever its target. The directory /proc/1/net,
// which an owner mounts to turn the route check on, and every other mount are carried over.
package routemount

import (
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
	"The subnet picker no longer checks this host's routes (docs/agent.md, Host routes, says how to turn the check on again)"

// Is says whether a mount of the type kind from source is that mount.
func Is(kind mount.Type, source string) bool { return kind == mount.TypeBind && source == Source }

// IsBind is Is for an entry of HostConfig.Binds, "source:target" or "source:target:options".
func IsBind(bind string) bool {
	source, _, ok := strings.Cut(bind, ":")
	return ok && source == Source
}

// Without is doc, the inspect of a container, without the mount: in HostConfig.Binds, HostConfig.Mounts and Mounts. It
// says whether the container was asked for it. One that has it only by --volumes-from was not, and comes back as it
// is: a create copied from it has the mount too. doc itself is not changed.
func Without(doc container.InspectResponse) (container.InspectResponse, bool) {
	if doc.HostConfig == nil {
		return doc, false
	}
	isMount := func(m mount.Mount) bool { return Is(m.Type, m.Source) }
	if !slices.ContainsFunc(doc.HostConfig.Binds, IsBind) && !slices.ContainsFunc(doc.HostConfig.Mounts, isMount) {
		return doc, false
	}
	host := *doc.HostConfig
	host.Binds = slices.DeleteFunc(slices.Clone(host.Binds), IsBind)
	host.Mounts = slices.DeleteFunc(slices.Clone(host.Mounts), isMount)
	doc.HostConfig = &host
	doc.Mounts = slices.DeleteFunc(slices.Clone(doc.Mounts), func(m container.MountPoint) bool { return Is(m.Type, m.Source) })
	return doc, true
}
