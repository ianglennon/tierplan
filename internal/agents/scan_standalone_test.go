// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors
//go:build integration

package agents_test

import (
	"encoding/json"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/server/servertest"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/proto/scantest"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
)

// scanRig is a standalone host running a real agent, the real scanner image and the
// scan fixture, with the fixture vulnerability DB placed in the scanner volume by hand
// (SeedScannerDB) before the agent starts unless the config leaves it out, and a server
// holding the agent's session.
type scanRig struct {
	host      *dockertest.Node
	srv       *servertest.Server
	env       servertest.Created
	sess      *tunnel.Session
	fixtureID string
}

// startScanRig builds the rig. Every slow step is followed by a context of its own: no
// context is held across the loads, the seeding or the agent's start.
func startScanRig(t *testing.T, o servertest.Options, otherImages ...string) *scanRig {
	t.Helper()
	return startScanRigWith(t, o, nil, nil, otherImages...)
}

// startScanRigWith is startScanRig for a test that tells the agent more (env holds
// KEY=VALUE settings added to the install command) or puts more on the host (prepare runs
// once the images and the DB are there, before the server starts).
func startScanRigWith(t *testing.T, o servertest.Options, env []string, prepare func(*dockertest.Node), otherImages ...string) *scanRig {
	t.Helper()
	return startScanRigCfg(t, o, scanRigConfig{env: env, prepare: prepare, seedDB: true, otherImages: otherImages})
}

// scanRigConfig is what startScanRigCfg builds the rig from.
type scanRigConfig struct {
	// env holds KEY=VALUE settings added to the agent's install command.
	env []string
	// prepare, when set, runs once the images (and the DB, when seedDB) are on the host,
	// before the server starts.
	prepare func(*dockertest.Node)
	// seedDB places the fixture vulnerability DB in the scanner volume before the agent
	// starts. A test of how the DB reaches a host leaves it false.
	seedDB bool
	// otherImages are loaded onto the host besides the agent, the scanner and the fixture.
	otherImages []string
}

// startScanRigCfg builds the rig c describes.
func startScanRigCfg(t *testing.T, o servertest.Options, c scanRigConfig) *scanRig {
	t.Helper()
	env, prepare, otherImages := c.env, c.prepare, c.otherImages
	host := dockertest.StartHost(t, "")
	dockertest.LoadAgentImage(t, host)
	dockertest.LoadScannerImage(t, host)
	for _, img := range otherImages {
		dockertest.LoadImage(t, img, host)
	}
	id := dockertest.LoadScanFixture(t, host)
	if c.seedDB {
		dockertest.SeedScannerDB(t, host)
	}
	if prepare != nil {
		prepare(host)
	}
	dumpOnFailure(t, host)
	o.Host = host.Gateway
	if o.ScanSetting == nil {
		// These tests scan on a real host, so scanning is on for the environment. The server's own source is the scan
		// policy, whose default is off, and an off environment has its agent's scanner and volume removed.
		o.ScanSetting = scanEverywhere{}
	}
	srv := servertest.Start(t, o)

	created := srv.CreateAgentEnvironment("")
	// A development agent honours the override, so it runs the image loaded above and
	// never pulls the pinned one.
	settings := " -e TIERPLAN_AGENT_SCANNER_IMAGE=" + dockertest.LocalScannerImage
	for _, e := range env {
		settings += " -e " + e
	}
	cmd := strings.Replace(created.Install.Standalone.Command, " "+created.Install.Image, settings+" "+created.Install.Image, 1)
	if cmd == created.Install.Standalone.Command {
		t.Fatal("could not add the scanner image override to the install command")
	}
	sh(t, host, cmd)
	srv.WaitOnline(created.ID, 60*time.Second)
	agents := srv.Agents(created.ID)
	if len(agents) != 1 {
		t.Fatalf("agents = %+v, want the one that enrolled", agents)
	}
	sess, err := srv.Core().Tunnel().AwaitSession(testsupport.Context(t), agents[0].ID, func(s *tunnel.Session) bool { return s != nil })
	if err != nil {
		t.Fatalf("the agent %s has no session: %v", agents[0].ID, err)
	}
	return &scanRig{host: host, srv: srv, env: created, sess: sess, fixtureID: id}
}

// scan asks the agent through the server's scan stream to scan the fixture and records
// the progress states it saw, in order.
func (r *scanRig) scan(t *testing.T, jobID string) (scanwire.ScanResult, []string) {
	t.Helper()
	var states []string
	res, err := r.sess.Scan(testsupport.Context(t), scanwire.ScanRequest{JobID: jobID, Image: scantest.FixtureRef}, func(p scanwire.ScanProgress) {
		states = append(states, p.State)
	})
	if err != nil {
		t.Fatalf("scan %s: %v", scantest.FixtureRef, err)
	}
	if res.Error != "" || res.Report == nil {
		t.Fatalf("scan %s: error %q (%s), report %v", scantest.FixtureRef, res.Error, res.Detail, res.Report != nil)
	}
	return res, states
}

// scannerContainers lists the IDs of the containers of this host that carry the scanner's
// role label, stopped ones included.
func (r *scanRig) scannerContainers(t *testing.T) []string {
	t.Helper()
	out, err := r.host.Sh(testsupport.Context(t), "docker ps -aq --no-trunc --filter label="+scanwire.RoleLabel+"="+scanwire.RoleScanner)
	if err != nil {
		t.Fatalf("list the scanner containers: %v: %s", err, out)
	}
	return strings.Fields(out)
}

// cannedFindingIDs are the vulnerability IDs of the canned Trivy report of the fixture, sorted.
func cannedFindingIDs(t *testing.T) []string {
	t.Helper()
	raw, ok := scantest.ReportFor(scantest.FixtureIdentity())
	if !ok {
		t.Fatal("the fixture has no canned report")
	}
	var rep struct {
		Results []struct {
			Vulnerabilities []struct {
				VulnerabilityID string `json:"VulnerabilityID"`
			} `json:"Vulnerabilities"`
		} `json:"Results"`
	}
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatalf("decode the canned report: %v", err)
	}
	var ids []string
	for _, res := range rep.Results {
		for _, v := range res.Vulnerabilities {
			ids = append(ids, v.VulnerabilityID)
		}
	}
	slices.Sort(ids)
	return ids
}

// TestStandaloneAgentScan runs the whole scan chain on a real engine (SC1, SC2, D-19a, A8):
// the real agent exports the loaded fixture image from its own socket, feeds it to one
// tierplan-scanner container running the real Trivy with the fixture DB, and the server
// gets the report through Session.Scan. The same test runs on Engine 24 with
// TIERPLAN_TEST_ENGINE=24, where the created-never-started probe container must work too.
func TestStandaloneAgentScan(t *testing.T) {
	r := startScanRig(t, servertest.Options{})

	t.Run("hello", func(t *testing.T) {
		f := r.sess.Facts.Scan
		if f == nil {
			t.Fatal("the hello carries no scan facts")
		}
		if f.State != wire.ScanStateIdle || f.DB != wire.ScanDBPresent || f.DBSchema != scantest.TrivyDBSchemaVersion {
			t.Errorf("scan facts = state %q reason %q db %q schema %d, want idle with the DB present at schema %d",
				f.State, f.Reason, f.DB, f.DBSchema, scantest.TrivyDBSchemaVersion)
		}
		md, err := scantest.FixtureDBMetadata()
		if err != nil {
			t.Fatal(err)
		}
		if at, err := time.Parse(time.RFC3339, f.DBUpdatedAt); err != nil || !at.Equal(md.UpdatedAt.Truncate(time.Second)) {
			t.Errorf("DBUpdatedAt = %q (%v), want the fixture DB's %s", f.DBUpdatedAt, err, md.UpdatedAt.Truncate(time.Second).Format(time.RFC3339))
		}
		if f.Scanner != "trivy" || f.ScannerVersion != scantest.TrivyVersion {
			t.Errorf("scanner = %q %q, want trivy %s", f.Scanner, f.ScannerVersion, scantest.TrivyVersion)
		}
	})

	t.Run("report", func(t *testing.T) {
		res, states := r.scan(t, "it-1")
		rep := res.Report
		if rep.Image.ConfigDigest != scantest.FixtureIdentity() {
			t.Errorf("config digest = %q, want %q", rep.Image.ConfigDigest, scantest.FixtureIdentity())
		}
		if want := "linux/" + runtime.GOARCH; rep.Image.Platform != want {
			t.Errorf("platform = %q, want the host's %q", rep.Image.Platform, want)
		}
		if rep.Scanner.Version != scantest.TrivyVersion {
			t.Errorf("scanner version = %q, want %q", rep.Scanner.Version, scantest.TrivyVersion)
		}
		md, err := scantest.FixtureDBMetadata()
		if err != nil {
			t.Fatal(err)
		}
		// The scanner's trailer carries the build time as RFC 3339, whole seconds.
		if want := md.UpdatedAt.Truncate(time.Second); !rep.DB.UpdatedAt.Equal(want) || rep.DB.Schema != scantest.TrivyDBSchemaVersion {
			t.Errorf("DB = schema %d built %s, want schema %d built %s", rep.DB.Schema, rep.DB.UpdatedAt, scantest.TrivyDBSchemaVersion, want)
		}
		if !rep.Analysable {
			t.Error("the report is not analysable")
		}
		var got []string
		for _, f := range rep.Findings {
			got = append(got, f.ID)
		}
		slices.Sort(got)
		if want := cannedFindingIDs(t); !slices.Equal(got, want) {
			t.Errorf("finding IDs = %v, want those of the canned report %v", got, want)
		}
		for _, want := range []string{scanwire.StateExporting, scanwire.StateScanning} {
			if !slices.Contains(states, want) {
				t.Errorf("progress states = %v, want %q among them", states, want)
			}
		}
	})

	t.Run("sandbox", func(t *testing.T) {
		r.scan(t, "it-sandbox")
		ids := r.scannerContainers(t)
		if len(ids) != 1 {
			t.Fatalf("scanner containers = %v, want exactly one", ids)
		}
		out, err := r.host.Sh(testsupport.Context(t), "docker inspect "+ids[0])
		if err != nil {
			t.Fatalf("inspect the scanner container: %v: %s", err, out)
		}
		var inspected []struct {
			Name       string
			Image      string
			State      struct{ Running bool }
			Config     struct{ User string }
			HostConfig struct {
				NetworkMode    string
				ReadonlyRootfs bool
				CapDrop        []string
				CapAdd         []string
				SecurityOpt    []string
				Memory         int64
				MemorySwap     int64
				PidsLimit      *int64
				Binds          []string
			}
			Mounts []struct{ Type, Name, Destination string }
		}
		if err := json.Unmarshal([]byte(out), &inspected); err != nil || len(inspected) != 1 {
			t.Fatalf("decode the inspect of the scanner container: %v: %s", err, out)
		}
		c, hc := inspected[0], inspected[0].HostConfig
		if !c.State.Running || strings.TrimPrefix(c.Name, "/") != scanwire.ContainerName {
			t.Errorf("scanner container = %q running %v, want %s running", c.Name, c.State.Running, scanwire.ContainerName)
		}
		if hc.NetworkMode != "none" {
			t.Errorf("NetworkMode = %q, want none", hc.NetworkMode)
		}
		if !hc.ReadonlyRootfs {
			t.Error("the root filesystem is writable")
		}
		if len(hc.CapDrop) != 1 || !strings.EqualFold(hc.CapDrop[0], "ALL") || len(hc.CapAdd) != 0 {
			t.Errorf("CapDrop = %v CapAdd = %v, want [ALL] and none", hc.CapDrop, hc.CapAdd)
		}
		if !slices.ContainsFunc(hc.SecurityOpt, func(o string) bool { return strings.HasPrefix(o, "no-new-privileges") }) {
			t.Errorf("SecurityOpt = %v, want no-new-privileges", hc.SecurityOpt)
		}
		if c.Config.User != "65532:65532" {
			t.Errorf("User = %q, want 65532:65532", c.Config.User)
		}
		if hc.Memory <= 0 || hc.Memory != hc.MemorySwap {
			t.Errorf("Memory = %d MemorySwap = %d, want a limit with no swap", hc.Memory, hc.MemorySwap)
		}
		if hc.PidsLimit == nil || *hc.PidsLimit != 256 {
			t.Errorf("PidsLimit = %v, want 256", hc.PidsLimit)
		}
		volumes := 0
		for _, m := range c.Mounts {
			if m.Type == "volume" && m.Name == scanwire.VolumeName && m.Destination == "/data" {
				volumes++
				continue
			}
			t.Errorf("unexpected mount %+v: the scanner has the one volume and nothing else", m)
		}
		if volumes != 1 || len(hc.Binds) != 0 {
			t.Errorf("volume mounts = %d binds = %v, want one volume and no binds", volumes, hc.Binds)
		}
		// 30-08: the engine reports the image ID where the agent's read-back looks for it, on
		// every engine the suite runs on.
		imageID, err := r.host.Sh(testsupport.Context(t), "docker image inspect -f '{{.Id}}' "+dockertest.LocalScannerImage)
		if err != nil {
			t.Fatalf("inspect %s on the host: %v: %s", dockertest.LocalScannerImage, err, imageID)
		}
		if got, want := c.Image, strings.TrimSpace(imageID); got != want || got == "" {
			t.Errorf("the container's Image = %q, the image's ID = %q: they must be equal", got, want)
		}

		// What the scanner sees from inside, which the inspect cannot say.
		out, err = r.host.Sh(testsupport.Context(t), "docker exec "+scanwire.ContainerName+" /usr/local/bin/tierplan-scanner selfcheck 2>/dev/null")
		if err != nil {
			t.Fatalf("selfcheck in the scanner container: %v: %s", err, out)
		}
		var self struct {
			UID          int      `json:"uid"`
			Interfaces   []string `json:"interfaces"`
			DockerSocket bool     `json:"dockerSocket"`
			ReadOnlyRoot bool     `json:"readOnlyRoot"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &self); err != nil {
			t.Fatalf("decode the selfcheck %q: %v", out, err)
		}
		if self.UID != 65532 || !slices.Equal(self.Interfaces, []string{"lo"}) || self.DockerSocket || !self.ReadOnlyRoot {
			t.Errorf("selfcheck = %+v, want uid 65532, only lo, no Docker socket and a read-only root", self)
		}
	})

	t.Run("reuse", func(t *testing.T) {
		r.scan(t, "it-reuse-1")
		first := r.scannerContainers(t)
		r.scan(t, "it-reuse-2")
		second := r.scannerContainers(t)
		if len(first) != 1 || !slices.Equal(first, second) {
			t.Errorf("scanner containers = %v then %v, want the same single container", first, second)
		}
	})

	t.Run("proxy refusal", func(t *testing.T) {
		// The same route the server uses for any Docker call to this agent. A save of the
		// image would hand the host's image layers to the server, so the agent's proxy
		// never allows it: only the agent exports, and only to the scanner.
		cli := dockertest.DialClient(t, r.sess.Transport().DialContext)
		rc, err := cli.ImageSave(testsupport.Context(t), []string{scantest.FixtureRef})
		if err == nil {
			_ = rc.Close()
			t.Fatal("the agent's proxy let an image save through")
		}
		if !strings.Contains(err.Error(), "agent_policy_denied") {
			t.Errorf("the refusal = %v, want the agent's policy denial", err)
		}
		st, err := r.sess.AwaitStatus(testsupport.Context(t), func(s tunnel.SessionStatus) bool {
			return s.LastDenial != nil && strings.Contains(s.LastDenial.Endpoint, "/images/")
		})
		if err != nil {
			t.Fatalf("the agent did not report its denial: %v (last %+v)", err, st.LastDenial)
		}
		if st.LastDenial.Method != "GET" {
			t.Errorf("the reported denial = %+v, want a GET", st.LastDenial)
		}
	})
}
