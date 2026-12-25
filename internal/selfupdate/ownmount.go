// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"maps"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
)

// coveringMount is the one of the mount points that holds dir: the longest that equals it or is a parent of it on whole
// path elements. The points and dir are clean paths.
func coveringMount(points []string, dir string) (at string, ok bool) {
	for _, p := range points {
		if (dir == p || strings.HasPrefix(dir, strings.TrimSuffix(p, "/")+"/")) && len(p) > len(at) {
			at, ok = p, true
		}
	}
	return at, ok
}

// resolvedDir is the data directory as a mount table names it: absolute, and with its symbolic links followed. A part
// that cannot be followed leaves the path as it was configured.
func resolvedDir(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	if target, err := filepath.EvalSymlinks(dir); err == nil {
		dir = target
	}
	return filepath.Clean(dir)
}

// documentDataMount is what an inspect document has mounted at dir or above it. A folder of --tmpfs is not among the
// Mounts, only in the host configuration, so both are asked.
func documentDataMount(doc container.InspectResponse, dir string) (container.MountPoint, bool) {
	at := map[string]container.MountPoint{}
	if doc.HostConfig != nil {
		for destination := range doc.HostConfig.Tmpfs {
			d := path.Clean(destination)
			at[d] = container.MountPoint{Type: mount.TypeTmpfs, Destination: d}
		}
	}
	for _, m := range doc.Mounts {
		m.Destination = path.Clean(m.Destination)
		at[m.Destination] = m
	}
	p, ok := coveringMount(slices.Collect(maps.Keys(at)), dir)
	return at[p], ok
}

// ownMount is one line of the server's own mountinfo: root is the path inside its file system that is mounted at point.
type ownMount struct{ root, point, fsType string }

// mountEscapes undoes what the kernel does to a path in mountinfo.
var mountEscapes = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)

// ownMounts are the mounts of a mountinfo by their mount point, without the root file system, which is no data mount.
// Of two mounts on one point the later one covers the earlier. A line of another form is left out.
func ownMounts(mountinfo string) map[string]ownMount {
	at := map[string]ownMount{}
	for line := range strings.Lines(mountinfo) {
		// Fields: id parent major:minor root mountpoint options [optional...] - fstype source superopts.
		f := strings.Fields(line)
		sep := slices.Index(f, "-")
		if sep < 6 || sep+1 >= len(f) {
			continue
		}
		m := ownMount{root: mountEscapes.Replace(f[3]), point: mountEscapes.Replace(f[4]), fsType: f[sep+1]}
		if m.point != "/" {
			at[m.point] = m
		}
	}
	return at
}

// ownDataMount says whether the inspected container can be this process, by what each of them has mounted over the data
// directory (D-40). With --network container:X the files the own ID is read from are those of X, so the engine answers
// with X, and an admin must not be given commands that stop it. own and theirs name the two mounts, for the log, when
// they differ. data is what dataMountOf says of doc's data mount.
//
// Without a mountinfo or a data directory there is nothing to compare, and neither is there when no side has a data
// mount: the capability then says that the data is on none.
func ownDataMount(mountinfo, dataDir string, doc container.InspectResponse, data dataMount) (same bool, own, theirs string) {
	if mountinfo == "" || dataDir == "" {
		return true, "", ""
	}
	dir, at := resolvedDir(dataDir), ownMounts(mountinfo)
	their, theyHave := documentDataMount(doc, dir)
	covering, weHave := coveringMount(slices.Collect(maps.Keys(at)), dir)
	if !theyHave && !weHave {
		return true, "", ""
	}
	// The own mount is looked for where the document has its own, and not at the deepest point: a bind mount carries the
	// host's mounts below it into the container, and the document does not list them.
	mine, found := at[their.Destination]
	if theyHave && found && sameMount(mine, their, data) {
		return true, "", ""
	}
	own, theirs = "no data mount", "no data mount"
	if !found {
		mine, found = at[covering]
	}
	if found {
		own = mine.root + " (" + mine.fsType + ") at " + mine.point
	}
	if theyHave {
		source := their.Source
		if source == "" {
			source = string(their.Type)
		}
		theirs = source + " at " + their.Destination
	}
	return false, own, theirs
}

// volumeRoot matches the root of a mount of a volume that lies in the engine's data root.
var volumeRoot = regexp.MustCompile(`/volumes/([^/]+)/_data$`)

// sameMount says whether an own mount can be the one the document has at the same place.
func sameMount(own ownMount, their container.MountPoint, data dataMount) bool {
	switch their.Type {
	case mount.TypeVolume:
		// A plain volume is the folder <name>/_data, wherever the engine keeps its volumes. A root inside it is a
		// subpath of it.
		if data.Plain {
			folder := "/" + their.Name + "/_data"
			return strings.HasSuffix(own.root, folder) || strings.Contains(own.root, folder+"/")
		}
		// A volume with a file system of its own (NFS, CIFS, a bound folder) has a root of another form, which says
		// nothing of its name: it cannot be compared, and the engine is trusted.
		m := volumeRoot.FindStringSubmatch(own.root)
		return m == nil || m[1] == their.Name
	case mount.TypeBind:
		return sameFolder(their.Source, own.root)
	case mount.TypeTmpfs:
		return own.fsType == "tmpfs"
	default:
		return true
	}
}

// sameFolder says whether the source of a bind mount on the host and the root of the own mount can be one folder. The
// root is the path inside its file system, so it is the end of the source when that file system is mounted below the
// host's root, "/" when the source is the file system itself, and can start with the name of a btrfs subvolume.
func sameFolder(source, root string) bool {
	s, r := elements(source), elements(root)
	return len(r) == 0 || endsWith(s, r) || endsWith(r, s) || slices.Equal(lastTwo(s), lastTwo(r))
}

// elements are the names of a path, none for "/".
func elements(p string) []string {
	return strings.FieldsFunc(p, func(c rune) bool { return c == '/' })
}

// endsWith says whether the last elements of p are all of end.
func endsWith(p, end []string) bool {
	return len(end) <= len(p) && slices.Equal(p[len(p)-len(end):], end)
}

// lastTwo are the last two elements of a path, or the one it has, without the @ that starts the name of a btrfs
// subvolume.
func lastTwo(p []string) []string {
	out := slices.Clone(p[max(0, len(p)-2):])
	for i := range out {
		out[i] = strings.TrimPrefix(out[i], "@")
	}
	return out
}
