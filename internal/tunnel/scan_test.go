// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package tunnel_test

import (
	"reflect"
	"testing"

	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/internal/tunnel/tunneltest"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
)

// The server runs a scan through one server-opened stream, and only on an agent that
// said in its handshake that it can scan (plan 30-10, D-17, D-19).

// scanFacts are the facts of an agent that can scan and is idle.
func scanFacts() *wire.ScanFacts {
	return &wire.ScanFacts{
		V: wire.ScanProtoVersion, Scanner: "trivy", ScannerVersion: "0.76.2", DB: wire.ScanDBPresent,
		State: wire.ScanStateIdle, Container: true, Volume: true,
	}
}

// scanAgent enrols an agent with the given scan facts whose streams are served by
// AnswerScan, and returns the server, its connection and the hub's session.
func scanAgent(t *testing.T, facts *wire.ScanFacts, onReq func(scanwire.ScanRequest) []any, onOff func(scanwire.ScanOff) scanwire.ScanOffResult) (*tunneltest.Server, *tunneltest.Conn, *tunnel.Session) {
	t.Helper()
	return scanAgentWith(t, nil, facts, onReq, onOff)
}

// scanAgentWith is scanAgent on a hub the test configures first.
func scanAgentWith(t *testing.T, configure func(*tunnel.Hub) *tunnel.Hub, facts *wire.ScanFacts, onReq func(scanwire.ScanRequest) []any, onOff func(scanwire.ScanOff) scanwire.ScanOffResult) (*tunneltest.Server, *tunneltest.Conn, *tunnel.Session) {
	t.Helper()
	srv := timed(t, configure)
	env := srv.NewEnvironment(t, "Production")
	c := srv.Dial(t, tunneltest.Agent{Token: env.Token, Scan: facts})
	if c.Welcome == nil {
		t.Fatalf("enrol was refused: %+v", c.Refuse)
	}
	c.AnswerScan(t, onReq, onOff)
	s, err := srv.Hub.AwaitSession(testsupport.Context(t), c.Identity.AgentID, func(s *tunnel.Session) bool { return s != nil })
	if err != nil {
		t.Fatal(err)
	}
	return srv, c, s
}

// goodReport is a valid report with two findings.
func goodReport() *scanwire.Report {
	return &scanwire.Report{
		V:          scanwire.ReportVersion,
		Image:      scanwire.ImageInfo{Ref: "nginx:1.27", ConfigDigest: "sha256:" + hex64("a"), Platform: "linux/amd64"},
		Scanner:    scanwire.ScannerInfo{Name: "trivy", Version: "0.76.2"},
		DB:         scanwire.DBInfo{Schema: 2},
		OS:         &scanwire.OSInfo{Family: "debian", Name: "12.5"},
		Analysable: true,
		Findings: []scanwire.Finding{
			{ID: "CVE-2024-0001", Pkg: "libc6", PkgType: "debian", Installed: "2.36-9", Fixed: "2.36-10", Status: "fixed", Severity: "HIGH"},
			{ID: "CVE-2024-0002", Pkg: "zlib1g", PkgType: "debian", Installed: "1.2.13", Status: "affected", Severity: "LOW"},
		},
		Counts:     scanwire.Counts{High: 1, Low: 1},
		DurationMs: 4200,
	}
}

// hex64 is a 64-character hex string made of c.
func hex64(c string) string {
	s := ""
	for range 64 {
		s += c
	}
	return s
}

func TestScanSuccessTranscript(t *testing.T) {
	report := goodReport()
	srv, c, s := scanAgent(t, scanFacts(), func(req scanwire.ScanRequest) []any {
		return []any{
			scanwire.ScanAccepted{T: scanwire.TypeScanAccepted, JobID: req.JobID, QueuePosition: 2},
			scanwire.ScanProgress{T: scanwire.TypeScanProgress, JobID: req.JobID, State: scanwire.StateExporting, Bytes: 1024},
			scanwire.ScanProgress{T: scanwire.TypeScanProgress, JobID: req.JobID, State: scanwire.StateScanning},
			scanwire.ScanResult{T: scanwire.TypeScanResult, JobID: req.JobID, Report: report},
		}
	}, nil)

	var states []string
	var positions []int
	res, err := s.Scan(testsupport.Context(t), scanwire.ScanRequest{JobID: "job-1", Image: "nginx:1.27", Platform: "linux/amd64"}, func(p scanwire.ScanProgress) {
		states = append(states, p.State)
		positions = append(positions, p.QueuePosition)
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Report == nil || res.Error != "" || res.JobID != "job-1" {
		t.Fatalf("result = %+v, want the report of job-1", res)
	}
	if !reflect.DeepEqual(res.Report, report) {
		t.Errorf("report = %+v, want %+v", res.Report, report)
	}
	if want := []string{scanwire.StateQueued, scanwire.StateExporting, scanwire.StateScanning}; !reflect.DeepEqual(states, want) {
		t.Errorf("progress states = %v, want %v", states, want)
	}
	if positions[0] != 2 {
		t.Errorf("the queued progress said position %d, want the accepted frame's 2", positions[0])
	}
	if got := c.ScanStreams.Load(); got != 1 {
		t.Errorf("the agent saw %d scan streams, want 1", got)
	}

	// The same through the hub, by agent ID.
	if _, err := srv.Hub.Scan(testsupport.Context(t), c.Identity.AgentID, scanwire.ScanRequest{JobID: "job-2", Image: "nginx:1.27"}, nil); err != nil {
		t.Fatalf("Hub.Scan: %v", err)
	}
}
