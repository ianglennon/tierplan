// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"log/slog"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The container of the own ID is confirmed by its data mount, by the rule of the install shape. Only an answer that
// names another container is a mismatch: what cannot be compared or asked is not known (D-40).
func TestConfirmSelf(t *testing.T) {
	const volumes = "/var/lib/docker/volumes/"
	plain := func(name string) dockertest.FakeVolume {
		return dockertest.FakeVolume{Name: name, Driver: dockerx.DriverLocal}
	}
	ownVolume := ownRootFS + ownLine(volumes+"tp-data/_data", "/data", "ext4")
	// A bind mount whose source is not the folder that the server has is settled by the database.
	dir, file, same := ownData(t)
	linked := documentWith(nil, bindAt("/opt/appdata/tierplan", dir))
	linkedRoot := ownLine("/mnt/disk1/tp", dir, "ext4")
	older := same
	older.ModTime = older.ModTime.Add(time.Nanosecond)

	for _, tc := range []struct {
		name      string
		mountinfo string
		dataDir   string
		document  container.InspectResponse
		volumes   []dockertest.FakeVolume
		files     map[string]dockertest.FakeFile
		change    func(*Options)
		want      SelfCheck
	}{
		{
			name: "the own container", mountinfo: ownVolume, dataDir: "/data",
			document: documentWith(nil, volumeAt("tp-data", "/data")), volumes: []dockertest.FakeVolume{plain("tp-data")},
			want: SelfConfirmed,
		},
		{
			name: "the own container by its database", mountinfo: linkedRoot, dataDir: dir, document: linked,
			files: map[string]dockertest.FakeFile{file: same}, want: SelfConfirmed,
		},
		{
			name: "another volume, as under --network container:X", mountinfo: ownVolume, dataDir: "/data",
			document: documentWith(nil, volumeAt("caddy_data", "/data")), volumes: []dockertest.FakeVolume{plain("caddy_data")},
			want: SelfMismatch,
		},
		{
			name: "a container without a data mount", mountinfo: ownVolume, dataDir: "/data",
			document: documentWith(nil), want: SelfMismatch,
		},
		{
			name: "another database", mountinfo: linkedRoot, dataDir: dir, document: linked,
			files: map[string]dockertest.FakeFile{file: older}, want: SelfMismatch,
		},
		{
			name: "no mount table", dataDir: "/data", document: documentWith(nil, volumeAt("caddy_data", "/data")),
			volumes: []dockertest.FakeVolume{plain("caddy_data")}, want: SelfUnknown,
		},
		{
			name: "no data directory", mountinfo: ownVolume, document: documentWith(nil, volumeAt("caddy_data", "/data")),
			want: SelfUnknown,
		},
		{
			name: "no ID", mountinfo: ownVolume, dataDir: "/data", document: documentWith(nil),
			change: func(o *Options) { o.SelfID = "" }, want: SelfUnknown,
		},
		{
			name: "no socket configured", mountinfo: ownVolume, dataDir: "/data", document: documentWith(nil),
			change: func(o *Options) { o.SocketPath = "" }, want: SelfUnknown,
		},
		{
			name: "no socket at the path", mountinfo: ownVolume, dataDir: "/data", document: documentWith(nil),
			change: func(o *Options) { o.SocketPath = filepath.Join(dir, "none.sock") }, want: SelfUnknown,
		},
		{
			name: "an ID the engine does not know", mountinfo: ownVolume, dataDir: "/data", document: documentWith(nil),
			change: func(o *Options) { o.SelfID = "ffffffffffff" }, want: SelfUnknown,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := tc.document
			doc.ID, doc.Name, doc.Config = "0123456789ab", "/answered", &container.Config{}
			fake := engineWithFiles(t, doc, dockertest.FakeConfig{Volumes: tc.volumes}, tc.files)
			s := reader(fake, doc, slog.New(slog.DiscardHandler))
			s.o.MountInfo, s.o.DataDir = tc.mountinfo, tc.dataDir
			if tc.change != nil {
				tc.change(&s.o)
			}

			if got := s.ConfirmSelf(testsupport.Context(t)); got != tc.want {
				t.Errorf("ConfirmSelf = %q, want %q", got, tc.want)
			}
			if w := fake.Writes(); len(w) != 0 {
				t.Errorf("writes = %q, want none", w)
			}
		})
	}

	// The engine takes the connection and never answers: the service's own time limit ends the question, since the
	// context of the test would let it run for far longer.
	t.Run("an engine that does not answer", func(t *testing.T) {
		doc := documentWith(nil)
		doc.ID, doc.Name, doc.Config = "0123456789ab", "/answered", &container.Config{}
		fake := engineWith(t, doc, dockertest.FakeConfig{ProbeHold: make(chan struct{})})
		s := reader(fake, doc, slog.New(slog.DiscardHandler))
		s.o.MountInfo, s.o.DataDir, s.o.Timeout = ownVolume, "/data", 100*time.Millisecond

		if got := s.ConfirmSelf(testsupport.Context(t)); got != SelfUnknown {
			t.Errorf("ConfirmSelf = %q, want %q", got, SelfUnknown)
		}
	})

	// A socket proxy that refuses the question about the database leaves the answer of the names, as for the shape.
	t.Run("the database cannot be asked about", func(t *testing.T) {
		doc := linked
		doc.ID, doc.Name, doc.Config = "0123456789ab", "/answered", &container.Config{}
		fake := dockertest.NewFake(t, dockertest.FakeConfig{Containers: []dockertest.FakeContainer{{
			ID: doc.ID, Names: []string{doc.Name}, State: "running",
			Inspect: dockertest.FakeInspect{Document: &doc, ArchiveStatus: http.StatusForbidden},
		}}})
		s := reader(fake, doc, slog.New(slog.DiscardHandler))
		s.o.MountInfo, s.o.DataDir = linkedRoot, dir

		if got := s.ConfirmSelf(testsupport.Context(t)); got != SelfMismatch {
			t.Errorf("ConfirmSelf = %q, want %q", got, SelfMismatch)
		}
	})
}
