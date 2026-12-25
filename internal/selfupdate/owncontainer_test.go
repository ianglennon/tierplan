// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"log/slog"
	"testing"

	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// ownRead is what Install answers for a server whose own mountinfo is mountinfo, when the engine answers its ID with
// doc and has the volumes.
func ownRead(t *testing.T, mountinfo, dataDir string, doc container.InspectResponse, volumes ...dockertest.FakeVolume) Install {
	t.Helper()
	doc.ID, doc.Name, doc.Config = "0123456789ab", "/answered", &container.Config{}
	s := reader(engineWith(t, doc, dockertest.FakeConfig{Volumes: volumes}), doc, slog.New(slog.DiscardHandler))
	s.o.MountInfo, s.o.DataDir = mountinfo, dataDir
	return s.Install(testsupport.Context(t))
}

// wantOwn fails unless in is the own container, or the answer for another one when own is false.
func wantOwn(t *testing.T, in Install, own bool) {
	t.Helper()
	switch {
	case own && in.Shape != DockerRun:
		t.Errorf("Install = %v, want the container to be taken for the own one", in)
	case !own && (in.Shape != Unmanaged || in.Reason != ContainerUnknown || in.Manual != nil):
		t.Errorf("Install = %v, want %v (%v) and no commands", in, Unmanaged, ContainerUnknown)
	}
}

// A volume of the local driver without options is a folder <name>/_data, so a data mount of any other form is not
// that volume. Under --network container:X the engine answers with X, whose volume must not be taken for the server's
// bind mount (D-40).
func TestOwnContainerPlainVolume(t *testing.T) {
	const volumes = "/var/lib/docker/volumes/"
	plain := dockertest.FakeVolume{Name: "caddy_data", Driver: dockerx.DriverLocal}
	theirs := documentWith(nil, volumeAt("caddy_data", "/data"))

	for _, tc := range []struct {
		name, root string
		own        bool
	}{
		{"a bind mount of the server", "/srv/tierplan", false},
		{"the server's whole file system", "/", false},
		{"another volume", volumes + "tp-data/_data", false},
		{"a folder that only ends like the volume", "/srv/_data", false},
		{"the volume itself", volumes + "caddy_data/_data", true},
		{"the volume on a volumes folder that is a file system of its own", "/caddy_data/_data", true},
		{"a folder inside the volume", volumes + "caddy_data/_data/inner", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantOwn(t, ownRead(t, ownRootFS+ownLine(tc.root, "/data", "ext4"), "/data", theirs, plain), tc.own)
		})
	}

	// A volume with a file system of its own has a root of any form, which says nothing of its name.
	t.Run("a volume with options", func(t *testing.T) {
		nfs := dockertest.FakeVolume{Name: "caddy_data", Driver: dockerx.DriverLocal, Options: map[string]string{"type": "nfs"}}
		wantOwn(t, ownRead(t, ownRootFS+ownLine("/export", "/data", "nfs4"), "/data", theirs, nfs), true)
	})
}
