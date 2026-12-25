// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
)

// ownLine is one line of a mountinfo: root is the path inside the file system, point where the server sees it. Both are
// escaped as the kernel escapes them.
func ownLine(root, point, fsType string) string {
	escape := strings.NewReplacer(`\`, `\134`, " ", `\040`, "\t", `\011`, "\n", `\012`)
	return "710 700 8:1 " + escape.Replace(root) + " " + escape.Replace(point) + " rw,relatime shared:1 - " + fsType + " /dev/sda1 rw\n"
}

// ownRootFS is the line of the container's own root file system, which is no data mount.
var ownRootFS = ownLine("/", "/", "overlay")

// volumeAt and bindAt are the Mounts entries of an inspect, as the engine documents them.
func volumeAt(name, destination string) container.MountPoint {
	return container.MountPoint{
		Type: mount.TypeVolume, Name: name, Source: "/var/lib/docker/volumes/" + name + "/_data", Destination: destination, RW: true,
	}
}

func bindAt(source, destination string) container.MountPoint {
	return container.MountPoint{Type: mount.TypeBind, Source: source, Destination: destination, RW: true}
}

// documentWith is an inspect document with these mounts and --tmpfs folders.
func documentWith(tmpfs []string, mounts ...container.MountPoint) container.InspectResponse {
	doc := container.InspectResponse{Mounts: mounts, HostConfig: &container.HostConfig{}}
	for _, d := range tmpfs {
		if doc.HostConfig.Tmpfs == nil {
			doc.HostConfig.Tmpfs = map[string]string{}
		}
		doc.HostConfig.Tmpfs[d] = ""
	}
	return doc
}

// The container the engine answered with is the server's own only when its data mount is the one the server sees
// (D-40). This is what the names of the two mounts say, which is the answer when they settle it and when the engine
// cannot be asked (TestOwnContainerAskedForItsDatabase).
func TestOwnDataMount(t *testing.T) {
	const volumes = "/var/lib/docker/volumes/"
	for _, tc := range []struct {
		name, mountinfo, dataDir string
		document                 container.InspectResponse
		same                     bool
	}{
		{"a volume whose name agrees", ownRootFS + ownLine(volumes+"tp-data/_data", "/data", "ext4"), "/data",
			documentWith(nil, volumeAt("tp-data", "/data")), true},
		{"a volume on a data root of its own partition", ownRootFS + ownLine("/volumes/tp-data/_data", "/data", "ext4"), "/data",
			documentWith(nil, volumeAt("tp-data", "/data")), true},
		{"a volume inside a dev-swarm node", ownLine(volumes+"node-1/_data/volumes/tp-data/_data", "/data", "ext4"), "/data",
			documentWith(nil, volumeAt("tp-data", "/data")), true},
		{"a volume of another name", ownRootFS + ownLine(volumes+"tp-data/_data", "/data", "ext4"), "/data",
			documentWith(nil, volumeAt("other-data", "/data")), false},
		{"a data mount of the server alone", ownRootFS + ownLine(volumes+"tp-data/_data", "/data", "ext4"), "/data",
			documentWith(nil, bindAt("/var/run/docker.sock", "/var/run/docker.sock")), false},
		{"a data mount of the document alone", ownRootFS, "/data",
			documentWith(nil, volumeAt("tp-data", "/data")), false},
		{"no data mount on either side", ownRootFS + ownLine("/x/hosts", "/etc/hosts", "ext4"), "/data",
			documentWith(nil, bindAt("/var/run/docker.sock", "/var/run/docker.sock")), true},
		{"a mount beside the data directory is not a data mount", ownRootFS + ownLine(volumes+"v/_data", "/data2", "ext4"), "/data",
			documentWith(nil, volumeAt("w", "/data2")), true},

		{"a bind mount of an equal path", ownLine("/srv/tierplan", "/data", "ext4"), "/data",
			documentWith(nil, bindAt("/srv/tierplan", "/data")), true},
		{"a bind mount on a file system of its own", ownLine("/tierplan", "/data", "ext4"), "/data",
			documentWith(nil, bindAt("/mnt/nas/tierplan", "/data")), true},
		{"a bind mount at the root of a file system", ownLine("/", "/data", "ext4"), "/data",
			documentWith(nil, bindAt("/mnt/disk", "/data")), true},
		{"a bind mount on a btrfs subvolume", ownLine("/@srv/tierplan", "/data", "btrfs"), "/data",
			documentWith(nil, bindAt("/srv/tierplan", "/data")), true},
		{"a bind mount that is a btrfs subvolume", ownLine("/@data", "/data", "btrfs"), "/data",
			documentWith(nil, bindAt("/data", "/data")), true},
		{"a bind mount inside a dev-swarm node", ownLine(volumes+"node-1/_data/srv/tierplan", "/data", "ext4"), "/data",
			documentWith(nil, bindAt("/srv/tierplan", "/data")), true},
		{"a bind mount of a path with a space", ownLine("/srv/tier plan", "/data", "ext4"), "/data",
			documentWith(nil, bindAt("/srv/tier plan", "/data")), true},
		{"a bind mount of another folder", ownLine("/srv/tierplan", "/data", "ext4"), "/data",
			documentWith(nil, bindAt("/srv/other", "/data")), false},
		{"a bind mount of a folder of the same name elsewhere", ownLine("/srv/a/tierplan", "/data", "ext4"), "/data",
			documentWith(nil, bindAt("/srv/b/tierplan", "/data")), false},
		{"a bind mount whose name only ends alike", ownLine("/x/oldtierplan", "/data", "ext4"), "/data",
			documentWith(nil, bindAt("/x/tierplan", "/data")), false},
		{"a volume where the document has a bind mount", ownLine(volumes+"tp-data/_data", "/data", "ext4"), "/data",
			documentWith(nil, bindAt("/srv/tierplan", "/data")), false},

		{"a volume with a file system of its own", ownLine("/", "/data", "nfs4"), "/data",
			documentWith(nil, volumeAt("tp-nfs", "/data")), true},
		{"a volume bound to a folder", ownLine("/srv/tierplan", "/data", "ext4"), "/data",
			documentWith(nil, volumeAt("tp-bound", "/data")), true},

		{"a data directory below a mounted volume", ownRootFS + ownLine(volumes+"tp-data/_data", "/data", "ext4"), "/data/tierplan",
			documentWith(nil, volumeAt("tp-data", "/data")), true},
		{"a data directory below another volume", ownRootFS + ownLine(volumes+"tp-data/_data", "/data", "ext4"), "/data/tierplan",
			documentWith(nil, volumeAt("other-data", "/data")), false},
		{"a mount of the host below a bind mount", ownLine("/mnt", "/data", "ext4") + ownLine("/", "/data/disk1", "ext4"), "/data/disk1/tierplan",
			documentWith(nil, bindAt("/mnt", "/data")), true},
		{"a deeper mount that the server does not have", ownLine(volumes+"tp-data/_data", "/data", "ext4"), "/data/tierplan",
			documentWith(nil, volumeAt("tp-data", "/data"), volumeAt("other", "/data/tierplan")), false},
		{"the later of two mounts on one folder counts", ownLine(volumes+"old/_data", "/data", "ext4") + ownLine(volumes+"tp-data/_data", "/data", "ext4"), "/data",
			documentWith(nil, volumeAt("tp-data", "/data")), true},

		{"--tmpfs on both sides", ownRootFS + ownLine("/", "/data", "tmpfs"), "/data",
			documentWith([]string{"/data"}), true},
		{"--tmpfs in the document alone", ownLine(volumes+"tp-data/_data", "/data", "ext4"), "/data",
			documentWith([]string{"/data"}), false},

		{"an empty mountinfo is not checked", "", "/data", documentWith(nil, volumeAt("other-data", "/data")), true},
		{"no data directory is not checked", ownLine(volumes+"tp-data/_data", "/data", "ext4"), "",
			documentWith(nil, volumeAt("other-data", "/data")), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ownDataMount(tc.mountinfo, tc.dataDir, tc.document, dataMount{})
			if got.same != tc.same {
				t.Errorf("ownDataMount = %+v, want same %t", got, tc.same)
			}
			if !got.same && (got.own == "" || got.theirs == "") {
				t.Errorf("a difference names own %q and container %q, want both, for the log", got.own, got.theirs)
			}
		})
	}

	// The configured data directory can be a symbolic link, and the mount is on what it leads to.
	t.Run("a data directory that is a symbolic link", func(t *testing.T) {
		tmp, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		target, link := filepath.Join(tmp, "mounted"), filepath.Join(tmp, "link")
		if err := os.Mkdir(target, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		mountinfo := ownRootFS + ownLine(volumes+"tp-data/_data", target, "ext4")
		if same := ownDataMount(mountinfo, link, documentWith(nil, volumeAt("tp-data", target)), dataMount{}).same; !same {
			t.Error("the same volume is not found through the link")
		}
		if same := ownDataMount(mountinfo, link, documentWith(nil, volumeAt("other-data", target)), dataMount{}).same; same {
			t.Error("another volume is taken for the own one: the link was not followed")
		}
	})
}
