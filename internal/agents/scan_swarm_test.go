// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors
//go:build swarm

package agents_test

import (
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/proto/scantest"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
)

// swarmScanOn answers "on" for every environment: the case scans on a real host, and the server's own source is the scan
// policy, whose default is off. An off environment has its agent's scanner and volume, the DB included, removed.
type swarmScanOn struct{}

func (swarmScanOn) ScanSetting(string) tunnel.ScanSetting { return tunnel.ScanSettingOn }

// sharedWorkerScan is SC1 on a swarm worker: on a swarm of three managers and a worker, the
// agent of the worker scans an image that is loaded on that worker and nowhere else, in a
// scanner container of its own on that worker, and the server gets a report that names the
// image, the platform, the scanner's version and the DB's build time. The fixture image, the
// scanner image and the vulnerability DB are put on the worker only, so a report can only
// have come from the worker's own engine: the managers have none of the three.
func sharedWorkerScan(t *testing.T, f *swarmFix) {
	worker := f.sw.Workers[0]
	dockertest.LoadScannerImage(t, worker)
	fixtureID := dockertest.LoadScanFixture(t, worker)
	dockertest.SeedScannerDB(t, worker)

	// The setting a host owner adds so a development agent runs the scanner image loaded
	// above and never pulls the pinned one. It is put in the text the server generated, before
	// the first update flag of the service, as installPrivileged does.
	const anchor = "--update-parallelism 1"
	cmd := f.env.Install.Swarm.Command
	withScanner := strings.Replace(cmd, anchor, "--env TIERPLAN_AGENT_SCANNER_IMAGE="+dockertest.LocalScannerImage+" "+anchor, 1)
	if withScanner == cmd {
		t.Fatalf("the generated swarm command has no %q to put the scanner image setting before:\n%s", anchor, cmd)
	}
	t.Logf("swarm install with the scanner image override on %s:\n%s", f.sw.Managers[0].Hostname, quiet(sh(t, f.sw.Managers[0], withScanner)))
	f.waitSwarmOnline(t, 4)

	agent, ok := f.agentOn(worker)
	if !ok {
		t.Fatalf("the worker %s has no agent among %+v", worker.Hostname, f.srv.Agents(f.env.ID))
	}
	sess, err := f.srv.Core().Tunnel().AwaitSession(testsupport.Context(t), agent.ID, func(s *tunnel.Session) bool { return s != nil })
	if err != nil {
		t.Fatalf("the agent %s of the worker has no session: %v", agent.ID, err)
	}

	facts := sess.Facts.Scan
	if facts == nil {
		t.Fatal("the worker's hello carries no scan facts")
	}
	if facts.State != wire.ScanStateIdle || facts.DB != wire.ScanDBPresent {
		t.Errorf("scan facts = state %q reason %q db %q, want idle with the DB present", facts.State, facts.Reason, facts.DB)
	}

	var states []string
	res, err := sess.Scan(testsupport.Context(t), scanwire.ScanRequest{JobID: "swarm-worker-1", Image: scantest.FixtureRef}, func(p scanwire.ScanProgress) {
		states = append(states, p.State)
	})
	if err != nil {
		t.Fatalf("scan %s through the worker's agent: %v", scantest.FixtureRef, err)
	}
	if res.Error != "" || res.Report == nil {
		t.Fatalf("scan %s: error %q (%s), report %v", scantest.FixtureRef, res.Error, res.Detail, res.Report != nil)
	}
	rep := res.Report
	if rep.Image.ConfigDigest != scantest.FixtureIdentity() {
		t.Errorf("config digest = %q, want %q (the image loaded as %s)", rep.Image.ConfigDigest, scantest.FixtureIdentity(), fixtureID)
	}
	if want := "linux/" + runtime.GOARCH; rep.Image.Platform != want {
		t.Errorf("platform = %q, want the worker's %q", rep.Image.Platform, want)
	}
	if rep.Scanner.Version != scantest.TrivyVersion {
		t.Errorf("scanner version = %q, want %q", rep.Scanner.Version, scantest.TrivyVersion)
	}
	md, err := scantest.FixtureDBMetadata()
	if err != nil {
		t.Fatal(err)
	}
	// The scanner's trailer carries the build time as RFC 3339, whole seconds.
	if want := md.UpdatedAt.Truncate(time.Second); !rep.DB.UpdatedAt.Equal(want) {
		t.Errorf("DB built %s, want the fixture DB's %s", rep.DB.UpdatedAt, want)
	}
	if !rep.Analysable {
		t.Error("the report is not analysable")
	}

	// The scanner container is on the worker and on no other node.
	for _, n := range f.sw.Nodes() {
		out, err := n.Sh(testsupport.Context(t), "docker ps -aq --filter label="+scanwire.RoleLabel+"="+scanwire.RoleScanner)
		if err != nil {
			t.Fatalf("list the scanner containers on %s: %v: %s", n.Hostname, err, out)
		}
		got := len(strings.Fields(out))
		want := 0
		if n == worker {
			want = 1
		}
		if got != want {
			t.Errorf("%s has %d scanner containers, want %d", n.Hostname, got, want)
		}
	}
}
