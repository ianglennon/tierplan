// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors
//go:build integration

package agents_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/server/servertest"
	"github.com/ianglennon/tierplan/proto/scantest"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// TestScanOffRemovesContainerAndVolume is SC2's off clause on a real host (D-03): after a
// scan, turning the scanning off through the server's channel makes the agent remove the
// scanner container and the tierplan-scanner volume, the vulnerability DB copy with it. The
// next scan request makes them again, and because the DB went with the volume it ends as
// db_missing: never a report, never a clean image.
func TestScanOffRemovesContainerAndVolume(t *testing.T) {
	r := startScanRig(t, servertest.Options{})
	r.scan(t, "off-1")
	if ids := r.scannerContainers(t); len(ids) != 1 {
		t.Fatalf("scanner containers after the scan = %v, want one", ids)
	}

	off, err := r.srv.Core().Tunnel().ScanOff(testsupport.Context(t), r.sess.AgentID)
	if err != nil {
		t.Fatalf("turn the scanning off: %v", err)
	}
	if !off.Removed || off.Error != "" {
		t.Fatalf("scan off = %+v, want removed with no error", off)
	}
	if ids := r.scannerContainers(t); len(ids) != 0 {
		t.Errorf("scanner containers after the off = %v, want none", ids)
	}
	if out, err := r.host.Sh(testsupport.Context(t), "docker volume ls -q --filter name="+scanwire.VolumeName); err != nil || strings.TrimSpace(out) != "" {
		t.Errorf("volumes named %s after the off = %q (%v), want none", scanwire.VolumeName, out, err)
	}

	// The next request makes the container and the volume again; the DB is not there.
	res, err := r.sess.Scan(testsupport.Context(t), scanwire.ScanRequest{JobID: "off-2", Image: scantest.FixtureRef}, nil)
	if err != nil {
		t.Fatalf("scan after the off: %v", err)
	}
	if res.Error != scanwire.ErrDBMissing || res.Report != nil {
		t.Errorf("the scan after the off ended with error %q (%s) and a report %v, want %s and no report", res.Error, res.Detail, res.Report != nil, scanwire.ErrDBMissing)
	}
	if ids := r.scannerContainers(t); len(ids) != 1 {
		t.Errorf("scanner containers after the next request = %v, want the one made again", ids)
	}
}

// TestUninstallRemovesTheScanner is D-05 on a real host: removing the environment with
// uninstallAgents leaves neither the agent's container, nor a scanner container, nor the
// tierplan-scanner volume.
func TestUninstallRemovesTheScanner(t *testing.T) {
	r := startScanRig(t, servertest.Options{})
	r.scan(t, "uninstall-1")
	if ids := r.scannerContainers(t); len(ids) != 1 {
		t.Fatalf("scanner containers after the scan = %v, want one", ids)
	}

	code, body := r.srv.Do(http.MethodDelete, "/api/environments/"+r.env.ID+"?uninstallAgents=true", nil)
	if code != http.StatusNoContent {
		t.Fatalf("DELETE = %d %s, want 204", code, body)
	}

	var agentC, scannerC, volumes string
	// testsupport: external, the agent's removal helper runs on the host
	r.srv.WaitFor("the host to be clean of the agent and the scanner", 90*time.Second, func() (bool, string) {
		a, aerr := r.host.Sh(execCtx(t, time.Minute), "docker ps -aq --filter name=tierplan-agent")
		s, serr := r.host.Sh(execCtx(t, time.Minute), "docker ps -aq --filter label="+scanwire.RoleLabel+"="+scanwire.RoleScanner)
		v, verr := r.host.Sh(execCtx(t, time.Minute), "docker volume ls -q --filter name="+scanwire.VolumeName)
		agentC, scannerC, volumes = strings.TrimSpace(a), strings.TrimSpace(s), strings.TrimSpace(v)
		return aerr == nil && serr == nil && verr == nil && agentC == "" && scannerC == "" && volumes == "",
			"agent containers: " + agentC + "; scanner containers: " + scannerC + "; scanner volumes: " + volumes
	})
}
