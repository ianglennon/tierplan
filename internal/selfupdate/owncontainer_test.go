// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

// ownData is a data directory with a database, and what the engine says of that file when it is the same one.
func ownData(t *testing.T) (dir, file string, same dockertest.FakeFile) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	file = filepath.Join(dir, "tierplan.db")
	if err := os.WriteFile(file, []byte("database"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A time with nanoseconds, which the comparison must keep.
	at := time.Date(2026, 9, 1, 10, 11, 12, 123456789, time.UTC)
	if err := os.Chtimes(file, at, at); err != nil {
		t.Fatal(err)
	}
	return dir, file, dockertest.FakeFile{Size: int64(len("database")), ModTime: at}
}

// Path names do not settle a bind mount whose source is not the folder that the server has, nor an own root of "/". The
// engine is then asked for the stat of the database in the data directory: the same size and time of change are the
// same mount, and another file or none is another container. Nothing is created for it, and it is not asked when the
// names settle the question. An engine that cannot answer leaves the rule of the names (D-40).
func TestOwnContainerAskedForItsDatabase(t *testing.T) {
	type answer struct {
		// files are what the engine answers for, by their name in the data directory.
		files  map[string]dockertest.FakeFile
		status int
		// changing writes the server's database again before every answer.
		changing bool
	}
	dir, file, same := ownData(t)
	has := func(f dockertest.FakeFile) answer {
		return answer{files: map[string]dockertest.FakeFile{"tierplan.db": f}}
	}
	older, shorter, link := same, same, same
	older.ModTime = older.ModTime.Add(time.Nanosecond)
	shorter.Size--
	link.LinkTarget = "/elsewhere"

	// A folder that is a symbolic link on the host: the engine has the path as it was asked for, and the server's mount
	// table the resolved one.
	linked := documentWith(nil, bindAt("/opt/appdata/tierplan", dir))
	linkedRoot := ownLine("/mnt/disk1/tp", dir, "ext4")
	// A whole file system, and a folder whose last parts agree: the names accept both.
	anyFolder := documentWith(nil, bindAt("/mnt/other", dir))
	wholeRoot := ownLine("/", dir, "ext4")
	alike := documentWith(nil, bindAt("/mnt/nas/tierplan", dir))
	alikeRoot := ownLine("/tierplan", dir, "ext4")

	for _, tc := range []struct {
		name      string
		mountinfo string
		document  container.InspectResponse
		engine    answer
		own       bool
		// asked is whether the engine is asked for the file.
		asked bool
	}{
		{"a folder that is a link, with the same file", linkedRoot, linked, has(same), true, true},
		{"a folder that is a link, with a file a nanosecond younger", linkedRoot, linked, has(older), false, true},
		{"a whole file system, with the same file", wholeRoot, anyFolder, has(same), true, true},
		{"a whole file system, with a file of another size", wholeRoot, anyFolder, has(shorter), false, true},
		{"a whole file system, without the file", wholeRoot, anyFolder, answer{}, false, true},
		{"names that agree, without the file", alikeRoot, alike, answer{}, false, true},
		{"a socket proxy refuses, names that agree", alikeRoot, alike, answer{status: http.StatusForbidden}, true, true},
		{"a socket proxy refuses, names that differ", linkedRoot, linked, answer{status: http.StatusForbidden}, false, true},
		{"the engine fails, names that agree", alikeRoot, alike, answer{status: http.StatusInternalServerError}, true, true},
		{"the database is a link", alikeRoot, alike, has(link), true, true},
		{"the database changes while it is asked about", alikeRoot, alike, answer{changing: true}, true, true},
		{"a source that is the folder of the server", ownLine("/srv/tierplan", dir, "ext4"),
			documentWith(nil, bindAt("/srv/tierplan", dir)), answer{}, true, false},
		{"a --tmpfs folder on both sides", ownLine("/", dir, "tmpfs"), documentWith([]string{dir}), answer{}, true, false},
		{"no mount of the server at that place", ownRootFS, anyFolder, has(same), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := tc.document
			doc.ID, doc.Name, doc.Config = "0123456789ab", "/answered", &container.Config{}
			inspect := dockertest.FakeInspect{Document: &doc, ArchiveStatus: tc.engine.status, Files: map[string]dockertest.FakeFile{}}
			for name, f := range tc.engine.files {
				inspect.Files[filepath.Join(dir, name)] = f
			}
			if tc.engine.changing {
				var writes atomic.Int64
				inspect.OnArchiveStat = func() {
					at := same.ModTime.Add(time.Duration(writes.Add(1)) * time.Second)
					if err := os.Chtimes(file, at, at); err != nil {
						t.Error(err)
					}
				}
				t.Cleanup(func() {
					if err := os.Chtimes(file, same.ModTime, same.ModTime); err != nil {
						t.Error(err)
					}
				})
			}
			fake := dockertest.NewFake(t, dockertest.FakeConfig{Containers: []dockertest.FakeContainer{{
				ID: doc.ID, Names: []string{doc.Name}, State: "running", Inspect: inspect,
			}}})
			s := reader(fake, doc, slog.New(slog.DiscardHandler))
			s.o.MountInfo, s.o.DataDir = tc.mountinfo, dir

			wantOwn(t, s.Install(testsupport.Context(t)), tc.own)

			if n := times(fake.RequestLines(), "HEAD /containers/"+doc.ID+"/archive"); (n > 0) != tc.asked {
				t.Errorf("the engine was asked for the file %d times, want asked: %t", n, tc.asked)
			}
			if w := fake.Writes(); len(w) != 0 {
				t.Errorf("writes = %q, want none", w)
			}
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
				t.Errorf("the data directory holds %d entries after the read (%v), want the database alone", len(entries), err)
			}
		})
	}

	// Without a database there is nothing to compare, and the names decide.
	t.Run("no database in the data directory", func(t *testing.T) {
		empty, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		wantOwn(t, ownRead(t, ownLine("/", empty, "ext4"), empty, documentWith(nil, bindAt("/mnt/other", empty))), true)
	})

	// A plain volume is settled by its name, and a folder inside it is not: another container can have the volume
	// whole, and --volumes-from carries a subpath that no document shows.
	t.Run("plain volumes", func(t *testing.T) {
		const volumes = "/var/lib/docker/volumes/"
		plain := dockertest.FakeVolume{Name: "tp-data", Driver: dockerx.DriverLocal}
		for _, tc := range []struct {
			name, root string
			own, asked bool
		}{
			{"the volume", volumes + "tp-data/_data", true, false},
			{"another folder", "/srv/tierplan", false, false},
			{"a folder inside it, without the file", volumes + "tp-data/_data/inner", false, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				doc := documentWith(nil, volumeAt("tp-data", dir))
				doc.ID, doc.Name, doc.Config = "0123456789ab", "/answered", &container.Config{}
				fake := engineWith(t, doc, dockertest.FakeConfig{Volumes: []dockertest.FakeVolume{plain}})
				s := reader(fake, doc, slog.New(slog.DiscardHandler))
				s.o.MountInfo, s.o.DataDir = ownLine(tc.root, dir, "ext4"), dir

				wantOwn(t, s.Install(testsupport.Context(t)), tc.own)

				if n := times(fake.RequestLines(), "HEAD /containers/"+doc.ID+"/archive"); (n > 0) != tc.asked {
					t.Errorf("the engine was asked for the file %d times, want asked: %t", n, tc.asked)
				}
			})
		}
	})
}

// Install learns from the server's own mount that its data is a folder inside the volume, and writes no line that would
// mount the whole volume.
func TestOwnDataInsideVolume(t *testing.T) {
	dir, file, same := ownData(t)
	doc := documentWith(nil, volumeAt("tp-data", dir))
	doc.ID, doc.Name, doc.Config = "0123456789ab", "/tierplan", &container.Config{Image: recordedImage}
	doc.HostConfig.VolumesFrom = []string{"other"}
	fake := engineWithFiles(t, doc, dockertest.FakeConfig{
		Volumes: []dockertest.FakeVolume{{Name: "tp-data", Driver: dockerx.DriverLocal}},
	}, map[string]dockertest.FakeFile{file: same})
	s := reader(fake, doc, slog.New(slog.DiscardHandler))
	s.o.MountInfo, s.o.DataDir = ownLine("/var/lib/docker/volumes/tp-data/_data/inner", dir, "ext4"), dir
	s.o.Target, s.o.RunningVersion = answering(offeredRelease(), nil), runningVersion

	in := s.Install(testsupport.Context(t))

	if in.Shape != DockerRun || in.Manual == nil {
		t.Fatalf("Install = %v with a manual: %t", in, in.Manual != nil)
	}
	for _, step := range in.Manual.Steps {
		if step.Kind == StepRun && strings.Contains(step.Command, "tp-data") {
			t.Errorf("the command mounts the whole volume:\n%s", step.Command)
		}
	}
	if !slices.Contains(in.Manual.MissingOptions, "--mount volume-subpath") {
		t.Errorf("missing options = %q, want the subpath named", in.Manual.MissingOptions)
	}
}
