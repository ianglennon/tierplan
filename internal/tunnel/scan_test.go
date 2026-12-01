// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package tunnel_test

import (
	"context"
	"errors"
	"net"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

func TestScanRefusesAnAgentTooOld(t *testing.T) {
	_, c, s := scanAgent(t, nil, func(scanwire.ScanRequest) []any { return nil }, nil)
	ctx := testsupport.Context(t)

	res, err := s.Scan(ctx, scanwire.ScanRequest{JobID: "job-1", Image: "nginx:1.27"}, nil)
	if !errors.Is(err, tunnel.ErrScanUnsupported) {
		t.Fatalf("Scan = %v, want ErrScanUnsupported", err)
	}
	if res.Report != nil || res.Error != "" {
		t.Errorf("Scan returned a result %+v for an agent that cannot scan: it must never read as a scan", res)
	}
	if _, err := s.ScanOff(ctx); !errors.Is(err, tunnel.ErrScanUnsupported) {
		t.Fatalf("ScanOff = %v, want ErrScanUnsupported", err)
	}
	if got := c.Streams.Load(); got != 0 {
		t.Fatalf("the agent was opened %d streams, want none: an old agent would log an unknown kind and a denied audit row", got)
	}
	if got := c.ScanStreams.Load(); got != 0 {
		t.Fatalf("the agent saw %d scan streams, want none", got)
	}
}

func TestScanRefusesABadRequestBeforeAnyStream(t *testing.T) {
	_, c, s := scanAgent(t, scanFacts(), func(scanwire.ScanRequest) []any { return nil }, nil)
	for name, req := range map[string]scanwire.ScanRequest{
		"no job ID":         {Image: "nginx"},
		"a job ID with a /": {JobID: "a/b", Image: "nginx"},
		"a long job ID":     {JobID: string(make([]byte, scanwire.MaxJobIDLen+1)), Image: "nginx"},
		"no image":          {JobID: "j"},
		"a long image":      {JobID: "j", Image: string(make([]byte, wire.MaxImageLen+1))},
		"a long platform":   {JobID: "j", Image: "nginx", Platform: string(make([]byte, scanwire.MaxPlatformLen+1))},
	} {
		if _, err := s.Scan(testsupport.Context(t), req, nil); !errors.Is(err, tunnel.ErrInvalidScanRequest) {
			t.Errorf("%s: Scan = %v, want ErrInvalidScanRequest", name, err)
		}
	}
	if got := c.Streams.Load(); got != 0 {
		t.Errorf("the agent was opened %d streams for requests that were never valid", got)
	}
}

func TestScanOffRoundTrip(t *testing.T) {
	var calls atomic.Int32
	srv, c, s := scanAgent(t, scanFacts(), nil, func(off scanwire.ScanOff) scanwire.ScanOffResult {
		if off.T != scanwire.TypeScanOff || off.ID == "" {
			t.Errorf("the agent got %+v, want a scan_off with an ID", off)
		}
		switch calls.Add(1) {
		case 1:
			return scanwire.ScanOffResult{Removed: true}
		case 2:
			return scanwire.ScanOffResult{Error: scanwire.OffErrRemoveFailed}
		case 3:
			// A code that is not one of the two the wire defines.
			return scanwire.ScanOffResult{Error: "the_disk_is_on_fire", Removed: true}
		}
		return scanwire.ScanOffResult{Error: scanwire.ErrInsecureSession}
	})

	res, err := s.ScanOff(testsupport.Context(t))
	if err != nil || !res.Removed || res.Error != "" {
		t.Fatalf("ScanOff = %+v, %v; want Removed", res, err)
	}
	res, err = s.ScanOff(testsupport.Context(t))
	if err != nil || res.Removed || res.Error != scanwire.OffErrRemoveFailed {
		t.Fatalf("ScanOff = %+v, %v; want the remove_failed answer as it is", res, err)
	}
	res, err = s.ScanOff(testsupport.Context(t))
	if err != nil || res.Removed || res.Error != scanwire.OffErrRemoveFailed {
		t.Fatalf("ScanOff = %+v, %v; want an unknown code to read as remove_failed and never as Removed", res, err)
	}
	res, err = srv.Hub.ScanOff(testsupport.Context(t), c.Identity.AgentID)
	if err != nil || res.Removed || res.Error != scanwire.ErrInsecureSession {
		t.Fatalf("Hub.ScanOff = %+v, %v; want insecure_session to pass through", res, err)
	}
	if _, err := srv.Hub.ScanOff(testsupport.Context(t), "no-such-agent"); !errors.Is(err, tunnel.ErrAgentGone) {
		t.Errorf("Hub.ScanOff of an agent with no session = %v, want ErrAgentGone", err)
	}
}

func TestScanStreamBudget(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, tunnel.MaxScanStreams+1)
	_, _, s := scanAgent(t, scanFacts(), func(scanwire.ScanRequest) []any {
		started <- struct{}{}
		return []any{tunneltest.Wait(release)}
	}, nil)
	ctx := testsupport.Context(t)

	var wg sync.WaitGroup
	for i := range tunnel.MaxScanStreams {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// The fake ends each stream without a result once released.
			_, _ = s.Scan(ctx, scanwire.ScanRequest{JobID: "job-" + string(rune('a'+i)), Image: "nginx"}, nil)
		}()
	}
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		wg.Wait()
	})
	for range tunnel.MaxScanStreams {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("the agent did not see every scan stream open")
		}
	}

	if _, err := s.Scan(ctx, scanwire.ScanRequest{JobID: "one-too-many", Image: "nginx"}, nil); !errors.Is(err, tunnel.ErrBusy) {
		t.Fatalf("Scan beyond the budget = %v, want ErrBusy", err)
	}
	if _, err := s.ScanOff(ctx); !errors.Is(err, tunnel.ErrBusy) {
		t.Fatalf("ScanOff beyond the budget = %v, want ErrBusy", err)
	}

	// Every scan slot is held, and the session's own streams are all still free: a
	// Docker call, a shell or a log follow opens its stream as usual.
	conn, err := s.Transport().DialContext(ctx, "unix", "docker")
	if err != nil {
		t.Fatalf("a Docker stream while every scan slot is held: %v", err)
	}
	_ = conn.Close()

	close(release)
	wg.Wait()
	// With the scans over, the slots are back.
	if _, err := s.ScanOff(ctx); errors.Is(err, tunnel.ErrBusy) {
		t.Fatalf("ScanOff after the scans ended = %v, want the slots to be free again", err)
	}
}

func TestScanIdleGapEndsTheWait(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	_, _, s := scanAgentWith(t, func(h *tunnel.Hub) *tunnel.Hub { return h.SetScanIdleGap(200 * time.Millisecond) }, scanFacts(), func(req scanwire.ScanRequest) []any {
		return []any{
			scanwire.ScanAccepted{T: scanwire.TypeScanAccepted, JobID: req.JobID},
			tunneltest.Wait(release),
		}
	}, nil)

	var seen []string
	res, err := s.Scan(testsupport.Context(t), scanwire.ScanRequest{JobID: "job-1", Image: "nginx"}, func(p scanwire.ScanProgress) { seen = append(seen, p.State) })
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("Scan = %v, want a timeout error for the silence", err)
	}
	if errors.Is(err, tunnel.ErrAgentGone) {
		t.Errorf("Scan = %v: a silent agent on a live session is not a gone agent", err)
	}
	if res.Report != nil || res.Error != "" {
		t.Errorf("a silent agent produced a result %+v", res)
	}
	if !reflect.DeepEqual(seen, []string{scanwire.StateQueued}) {
		t.Errorf("progress = %v, want the one queued the accepted frame made", seen)
	}
}

func TestScanCancelEndsAtOnce(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	// The idle gap is the shipped minute, so a cancel that did not end the read
	// would show as a long wait.
	_, _, s := scanAgent(t, scanFacts(), func(req scanwire.ScanRequest) []any {
		return []any{
			scanwire.ScanAccepted{T: scanwire.TypeScanAccepted, JobID: req.JobID},
			tunneltest.Wait(release),
		}
	}, nil)

	ctx, cancel := context.WithCancel(testsupport.Context(t))
	defer cancel()
	queued := make(chan struct{})
	var once sync.Once
	go func() {
		<-queued
		cancel()
	}()
	start := time.Now()
	_, err := s.Scan(ctx, scanwire.ScanRequest{JobID: "job-1", Image: "nginx"}, func(scanwire.ScanProgress) { once.Do(func() { close(queued) }) })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Scan = %v, want context.Canceled", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("Scan took %v to end after the cancel, want at once", d)
	}
}
