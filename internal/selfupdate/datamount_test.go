// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"bytes"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// What holds the data directory is read from the mounts and the --tmpfs folders together, the longest match first, and
// a volume is anonymous by its label alone (D-39).
func TestDataMount(t *testing.T) {
	const (
		digits   = "7f9c2ba4e88f827d616045507605853ed73b8093f6efbc88eb1a6eacfa66ef26"
		anonKey  = "com.docker.volume.anonymous"
		rootPath = "/var/lib/docker/volumes/"
		// A volume that is in memory is read as any volume, and is a tmpfs all the same.
		inMemory = "a local volume that is a tmpfs"
	)
	volumes := []dockertest.FakeVolume{
		{Name: "tp-data", Driver: "local", Labels: map[string]string{"com.docker.compose.project": "tp"}},
		{Name: digits, Driver: "local"},
		{Name: "anon-empty", Driver: "local", Labels: map[string]string{anonKey: ""}},
		{Name: "anon-value", Driver: "local", Labels: map[string]string{anonKey: "true"}},
		{Name: "cluster-data", Driver: "csi-plugin"},
		{Name: "in-memory", Driver: "local", Options: map[string]string{"type": "tmpfs", "device": "tmpfs"}},
		{Name: "in-ramfs", Driver: "local", Options: map[string]string{"type": "ramfs", "device": "ramfs"}},
		{Name: "on-a-share", Driver: "local", Options: map[string]string{"type": "nfs", "device": ":/srv/tierplan"}},
		// These name their server in the device, so that no addr= among the options says that they mount from elsewhere.
		{Name: "on-ceph", Driver: "local", Options: map[string]string{"type": "ceph", "device": "10.0.0.5:6789:/tierplan"}},
		{Name: "on-gluster", Driver: "local", Options: map[string]string{"type": "glusterfs", "device": "server:/tierplan"}},
		{Name: "on-9p", Driver: "local", Options: map[string]string{"type": "9p", "o": "trans=virtio", "device": "tierplan"}},
	}
	// volume is what is known of a volume that was read.
	volume := func(name, destination string, anonymous bool) dataMount {
		return dataMount{
			Kind: mountVolume, Name: name, Source: rootPath + name + "/_data", Destination: destination,
			Anonymous: anonymous, AnonymousKnown: true, Plain: true, LocalKnown: true,
		}
	}
	// elsewhere is a volume that is not the node's own.
	elsewhere := func(name, destination string) dataMount {
		d := volume(name, destination, false)
		d.Plain, d.NotLocal = false, true
		return d
	}
	for _, tc := range []struct {
		name, dataDir string
		document      container.InspectResponse
		want          dataMount
	}{
		{"a named volume", "/data", documentWith(nil, volumeAt("tp-data", "/data")), volume("tp-data", "/data", false)},
		{"a named volume of 64 digits", "/data", documentWith(nil, volumeAt(digits, "/data")), volume(digits, "/data", false)},
		{"an anonymous volume", "/data", documentWith(nil, volumeAt("anon-empty", "/data")), volume("anon-empty", "/data", true)},
		{"an anonymous volume whose label has a value", "/data", documentWith(nil, volumeAt("anon-value", "/data")),
			volume("anon-value", "/data", true)},
		{"a cluster volume", "/data",
			documentWith(nil, container.MountPoint{Type: mount.TypeCluster, Name: "cluster-data", Source: rootPath + "cluster-data/_data", Destination: "/data"}),
			elsewhere("cluster-data", "/data")},
		{inMemory, "/data", documentWith(nil, volumeAt("in-memory", "/data")),
			dataMount{Kind: mountTmpfs, Destination: "/data"}},
		{"a local volume that is a ramfs", "/data", documentWith(nil, volumeAt("in-ramfs", "/data")),
			dataMount{Kind: mountTmpfs, Destination: "/data"}},
		{"a local volume on a share", "/data", documentWith(nil, volumeAt("on-a-share", "/data")),
			elsewhere("on-a-share", "/data")},
		{"a local volume on Ceph", "/data", documentWith(nil, volumeAt("on-ceph", "/data")), elsewhere("on-ceph", "/data")},
		{"a local volume on GlusterFS", "/data", documentWith(nil, volumeAt("on-gluster", "/data")),
			elsewhere("on-gluster", "/data")},
		{"a local volume on 9p", "/data", documentWith(nil, volumeAt("on-9p", "/data")), elsewhere("on-9p", "/data")},
		{"a bind mount", "/data", documentWith(nil, bindAt("/srv/tierplan", "/data")),
			dataMount{Kind: mountBind, Source: "/srv/tierplan", Destination: "/data"}},
		{"a volume above the data directory", "/data/tierplan",
			documentWith(nil, bindAt("/var/run/docker.sock", "/var/run/docker.sock"), volumeAt("tp-data", "/data")),
			volume("tp-data", "/data", false)},
		{"a volume beside the data directory", "/data", documentWith(nil, volumeAt("tp-data", "/data2")),
			dataMount{Kind: mountNone}},
		{"--tmpfs", "/data", documentWith([]string{"/data"}), dataMount{Kind: mountTmpfs, Destination: "/data"}},
		{"--tmpfs written with a slash at its end", "/data", documentWith([]string{"/data/"}),
			dataMount{Kind: mountTmpfs, Destination: "/data"}},
		{"a mount of type tmpfs", "/data",
			documentWith(nil, container.MountPoint{Type: mount.TypeTmpfs, Destination: "/data"}),
			dataMount{Kind: mountTmpfs, Destination: "/data"}},
		{"a tmpfs below a volume", "/data/x", documentWith([]string{"/data/x"}, volumeAt("tp-data", "/data")),
			dataMount{Kind: mountTmpfs, Destination: "/data/x"}},
		{"a mount of another type", "/data",
			documentWith(nil, container.MountPoint{Type: mount.TypeImage, Source: "alpine", Destination: "/data"}),
			dataMount{Kind: mountNone}},
		{"nothing", "/data", documentWith(nil), dataMount{Kind: mountNone}},
		{"no host configuration", "/data", container.InspectResponse{}, dataMount{Kind: mountNone}},
		{"no data directory", "", documentWith(nil, volumeAt("tp-data", "/data")), dataMount{Kind: mountNone}},
		{"a volume the engine does not have", "/data", documentWith(nil, volumeAt("gone", "/data")),
			dataMount{Kind: mountVolume, Name: "gone", Source: rootPath + "gone/_data", Destination: "/data"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := dockertest.NewFake(t, dockertest.FakeConfig{Volumes: volumes})
			cli, err := dockerx.New(fake)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cli.Close() })
			s := New(Options{Log: slog.New(slog.DiscardHandler)})

			got := s.dataMountOf(testsupport.Context(t), cli, tc.document, tc.dataDir)

			if got != tc.want {
				t.Errorf("dataMountOf = %+v, want %+v", got, tc.want)
			}
			// Only a volume is asked about.
			asked := slices.ContainsFunc(fake.RequestLines(), func(l string) bool { return strings.HasPrefix(l, "GET /volumes/") })
			volumeRead := tc.want.Kind == mountVolume || tc.name == inMemory || tc.name == "a local volume that is a ramfs"
			if asked != volumeRead {
				t.Errorf("requests %q, want a volume read: %t", fake.RequestLines(), volumeRead)
			}
		})
	}

	// A read that fails leaves the mount with its name, and says that it is not known whether it is anonymous.
	t.Run("a volume read that fails", func(t *testing.T) {
		fake := dockertest.NewFake(t, dockertest.FakeConfig{
			Volumes: volumes, FailRead: func(string) string { return "the daemon is unwell" },
		})
		cli, err := dockerx.New(fake)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cli.Close() })
		logs := &bytes.Buffer{}
		s := New(Options{Log: slog.New(slog.NewJSONHandler(logs, nil))})

		got := s.dataMountOf(testsupport.Context(t), cli, documentWith(nil, volumeAt("anon-empty", "/data")), "/data")

		want := dataMount{Kind: mountVolume, Name: "anon-empty", Source: rootPath + "anon-empty/_data", Destination: "/data"}
		if got != want {
			t.Errorf("dataMountOf = %+v, want %+v", got, want)
		}
		for _, part := range []string{`"level":"WARN"`, "read the data volume", "the daemon is unwell"} {
			if !strings.Contains(logs.String(), part) {
				t.Errorf("the log %s does not hold %q", logs, part)
			}
		}
	})
}
