// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"context"
	"slices"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/ianglennon/tierplan/internal/dockerx"
)

// labelAnonymousVolume is the label the engine puts on a volume it named itself, with an empty value.
const labelAnonymousVolume = "com.docker.volume.anonymous"

// mountKind is what kind of thing a data directory is mounted from.
type mountKind string

// The kinds of a data mount. With mountNone the data is in the container's own layer and goes with it. A volume that
// is in memory is mountTmpfs.
const (
	mountNone   mountKind = "none"
	mountVolume mountKind = "volume"
	mountBind   mountKind = "bind"
	mountTmpfs  mountKind = "tmpfs"
)

// dataMount is what the data directory is mounted from.
type dataMount struct {
	Kind mountKind
	// Name is a volume's name. Source is the path on the host of a volume or a bind mount, and Destination where the
	// container has the mount, which can be above the data directory.
	Name, Source, Destination string
	// Anonymous and AnonymousKnown are set for a volume only. Not known means that the volume could not be read.
	Anonymous, AnonymousKnown bool
	// Plain is that a volume is of the local driver and has no options, so that it is a folder <name>/_data. It is false
	// for a volume that could not be read.
	Plain bool
	// Inside is that the server's own mount shows a folder inside the plain volume, not the volume itself. read sets it,
	// from the mount table.
	Inside bool
	// NotLocal and LocalKnown are set for a volume only. NotLocal is that it is not the node's own: it is of another
	// driver than local, or a local one that mounts from another machine (D-12). LocalKnown is false for a volume that
	// could not be read.
	NotLocal, LocalKnown bool
}

// dataMountOf says what the data directory dataDir is mounted from, by the inspect document of the server's container:
// the longest mount or --tmpfs folder that holds it (D-39). The image declares /data as a volume, so a container that
// was started without a mount there has an anonymous one.
func (s *Service) dataMountOf(ctx context.Context, client *dockerx.Client, document container.InspectResponse, dataDir string) dataMount {
	none := dataMount{Kind: mountNone}
	if dataDir == "" {
		return none
	}
	m, ok := DocumentDataMount(document, resolvedDir(dataDir))
	if !ok {
		return none
	}
	d := dataMount{Destination: m.Destination}
	switch m.Type {
	case mount.TypeBind:
		d.Kind, d.Source = mountBind, m.Source
	case mount.TypeTmpfs:
		d.Kind = mountTmpfs
	case mount.TypeVolume, mount.TypeCluster:
		d.Kind, d.Name, d.Source = mountVolume, m.Name, m.Source
		// The label says whether it is anonymous. The form of the name does not: a volume can be given 64 digits.
		volume, _, err := client.VolumeDetail(ctx, m.Name)
		if err != nil {
			s.warn("whether the data volume is anonymous could not be read", err,
				"step", "read the data volume", "volume", m.Name)
			return d
		}
		// A volume of the local driver can be in memory itself (tmpfs, ramfs), which is emptied when its last container
		// stops.
		if t := volume.Options["type"]; volume.Driver == dockerx.DriverLocal && (t == "tmpfs" || t == "ramfs") {
			return dataMount{Kind: mountTmpfs, Destination: m.Destination}
		}
		_, d.Anonymous = volume.Labels[labelAnonymousVolume]
		d.AnonymousKnown = true
		d.Plain = volume.Driver == dockerx.DriverLocal && len(volume.Options) == 0
		d.NotLocal, d.LocalKnown = !staysOnNode(volume.Driver, volume.Options), true
	default:
		return none
	}
	return d
}

// networkTypes are the types of a volume of the local driver that mounts from another machine.
var networkTypes = []string{"nfs", "nfs4", "cifs", "smb3", "ceph", "glusterfs", "9p"}

// staysOnNode reports whether a volume of driver with options is the node's own: of the local driver, of no network
// type and with no address among its mount options. The options can hold a password, and no part of them leaves this
// function: neither they nor the driver's name are logged or returned (D-12).
func staysOnNode(driver string, options map[string]string) bool {
	if driver != dockerx.DriverLocal || slices.Contains(networkTypes, options["type"]) {
		return false
	}
	return !slices.ContainsFunc(strings.Split(options["o"], ","), func(option string) bool {
		return strings.HasPrefix(option, "addr=")
	})
}
