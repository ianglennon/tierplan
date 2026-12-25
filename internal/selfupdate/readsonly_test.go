// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"log/slog"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// probeLine is the one request of a reading that is no read, letter for letter (D-41). No container can have that name.
const probeLine = "POST /containers/.tierplan-readiness-probe/stop"

// pingFallback is what the client asks when the engine does not answer a HEAD of /_ping. It is the one entry of the
// list that no recorded install needs.
const pingFallback = "the ping's fallback"

// allowedReads is every request that reading the install and its readiness may send (D-29, D-42), by what it is for.
// Each names the fixture's own values, so that the inspect of another container or image does not match. A request that
// is not here is a fault of the code: change the code, not this list.
func allowedReads(in *install) map[string]string {
	list := map[string]string{
		"the ping":                "HEAD /_ping",
		pingFallback:              "GET /_ping",
		"the engine's info":       "GET /info",
		"the own container":       "GET /containers/" + in.doc.ID + "/json",
		"the own image":           "GET /images/" + in.doc.Image + "/json",
		"the image of the offer":  "GET /images/ghcr.io/ianglennon/tierplan@" + offeredRelease().Digest + "/json",
		"the swarm nodes":         "GET /nodes",
		"the probe of the socket": probeLine,
	}
	// Only for an install whose data mounts the names do not settle (D-40).
	if in.asks {
		list["the file in the data directory"] = "HEAD /containers/" + in.doc.ID + "/archive"
	}
	for _, m := range in.doc.Mounts {
		if m.Destination == configuredDataDir {
			list["the data volume"] = "GET /volumes/" + m.Name
		}
	}
	if id := in.doc.Config.Labels["com.docker.swarm.service.id"]; id != "" {
		list["the swarm service"] = "GET /services/" + id
	}
	return list
}

// unlisted is the lines that no entry of the list matches.
func unlisted(lines []string, list map[string]string) []string {
	allowed := map[string]bool{}
	for _, line := range list {
		allowed[line] = true
	}
	return slices.DeleteFunc(slices.Clone(lines), func(line string) bool { return allowed[line] })
}

// times counts how often line was asked for.
func times(lines []string, line string) int {
	n := 0
	for _, l := range lines {
		if l == line {
			n++
		}
	}
	return n
}

// Reading the shape and the readiness changes nothing on a host: over every recorded install, the engine is sent only
// the requests of the list, and every entry of it is needed (D-29). The package is read alone, since the background
// readers of a whole server would add requests of their own.
func TestReadsOnly(t *testing.T) {
	needed, used := map[string]bool{}, map[string]bool{}
	// Every recorded install, and one more whose data mounts only the engine can tell apart.
	const unsettled = "a bind mount that the names do not settle"
	for _, name := range append(slices.Clone(recordings), unsettled) {
		t.Run(name, func(t *testing.T) {
			var in *install
			f := allGood()
			var files map[string]dockertest.FakeFile
			if name != unsettled {
				in = goodInstall(t, name)
			} else {
				in = goodInstall(t, "docker-run.json")
				in.asks = true
				dir, _, same := ownData(t)
				withoutDataMount(in)
				in.doc.Mounts = append(in.doc.Mounts, bindAt("/opt/appdata/tierplan", dir))
				files = map[string]dockertest.FakeFile{filepath.Join(dir, "tierplan.db"): same}
				f.options = func(o *Options) { o.DataDir, o.MountInfo = dir, ownLine("/mnt/disk1/tp", dir, "ext4") }
			}
			withImage(in)
			withPulled(in)
			// A container beside TierPlan's, which no reading may look at or touch.
			in.engine.Containers = []dockertest.FakeContainer{{ID: "bystander", Names: []string{"/bystander"}, State: "running"}}
			fake := engineWithFiles(t, in.doc, in.engine, files)
			s := f.service(in, fake, slog.New(slog.DiscardHandler))

			if got := s.Install(testsupport.Context(t)); got.Manual == nil {
				t.Fatalf("there is no manual, so not all that Install reads was read: %s", got.NoCommand)
			}
			install := fake.RequestLines()
			got := s.Preflight(testsupport.Context(t))
			all := fake.RequestLines()
			if got.Checks[0].State != Passed || got.Checks[4].State != Passed {
				t.Fatalf("the engine was not read through: %+v", got.Checks)
			}

			list := allowedReads(in)
			if other := unlisted(all, list); len(other) != 0 {
				t.Errorf("requests that are not on the list: %q", other)
			}
			if n := times(install, probeLine); n != 0 {
				t.Errorf("Install sent the probe %d times", n)
			}
			if n := times(all[len(install):], probeLine); n != 1 {
				t.Errorf("Preflight sent the probe %d times, want once", n)
			}
			// The one write the engine was sent is the probe.
			if w := fake.Writes(); len(w) != 1 {
				t.Errorf("writes = %q, want the probe alone", w)
			}
			for what, line := range list {
				needed[what] = true
				if slices.Contains(all, line) {
					used[what] = true
				}
			}

			cli, err := dockerx.New(fake)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cli.Close() })
			for _, id := range []string{in.doc.ID, "bystander"} {
				c, err := cli.ContainerOwnership(testsupport.Context(t), id)
				if err != nil || !c.Running {
					t.Errorf("the container %s after the reads: running %t, %v", id, c.Running, err)
				}
			}
		})
	}
	// The list is no wider than what is needed.
	for what := range needed {
		if !used[what] && what != pingFallback {
			t.Errorf("no install needed %q: take it off the list", what)
		}
	}
	for _, what := range []string{"the data volume", "the swarm service", "the file in the data directory"} {
		if !needed[what] {
			t.Errorf("no install has %q", what)
		}
	}

	t.Run("what is not on the list is seen", func(t *testing.T) {
		in := goodInstall(t, "docker-run.json")
		bad := []string{"POST /containers/" + in.doc.ID + "/stop", "GET /containers/OTHER/json", "HEAD /containers/" + in.doc.ID + "/archive"}
		if got := unlisted(append([]string{probeLine, "GET /info"}, bad...), allowedReads(in)); !slices.Equal(got, bad) {
			t.Errorf("unlisted = %q, want %q", got, bad)
		}
	})
}
