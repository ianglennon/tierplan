// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package tunnel_test

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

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
	}, func(scanwire.ScanOff) scanwire.ScanOffResult { return scanwire.ScanOffResult{Removed: true} })
	ctx := testsupport.Context(t)

	var wg sync.WaitGroup
	for i := range tunnel.MaxScanStreams {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// The fake ends each stream without a result once released.
			_, _ = s.Scan(ctx, scanwire.ScanRequest{JobID: "job-" + strconv.Itoa(i), Image: "nginx"}, nil)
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
	// Turning scanning off is never refused for a full scan queue: it has slots of
	// its own (SV-03). The fake answers it while every scan stream is still held.
	if res, err := s.ScanOff(ctx); err != nil || !res.Removed {
		t.Fatalf("ScanOff while every scan slot is held = %+v, %v, want it sent and answered", res, err)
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
	// would end in the idle-gap error (or the shared deadline), never in context.Canceled.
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
	_, err := s.Scan(ctx, scanwire.ScanRequest{JobID: "job-1", Image: "nginx"}, func(scanwire.ScanProgress) { once.Do(func() { close(queued) }) })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Scan = %v, want context.Canceled", err)
	}
}

// scanOnce answers one scan with the given frames and returns what Scan made of it.
func scanOnce(t *testing.T, frames func(jobID string) []any) (scanwire.ScanResult, error) {
	t.Helper()
	_, _, s := scanAgent(t, scanFacts(), func(req scanwire.ScanRequest) []any { return frames(req.JobID) }, nil)
	return s.Scan(testsupport.Context(t), scanwire.ScanRequest{JobID: "job-1", Image: "nginx"}, nil)
}

func TestScanKnownErrorCodePassesThrough(t *testing.T) {
	res, err := scanOnce(t, func(job string) []any {
		return []any{scanwire.ScanResult{T: scanwire.TypeScanResult, JobID: job, Error: scanwire.ErrDBMissing, Detail: "line one\nline two\x1b[31m"}}
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Error != scanwire.ErrDBMissing || res.Report != nil {
		t.Fatalf("result = %+v, want db_missing as the agent sent it", res)
	}
	if res.Detail != "line one\nline two[31m" {
		t.Errorf("detail = %q, want the escape byte stripped and the newline kept", res.Detail)
	}
}

func TestScanUnknownCodeBecomesScannerError(t *testing.T) {
	res, err := scanOnce(t, func(job string) []any {
		return []any{scanwire.ScanResult{T: scanwire.TypeScanResult, JobID: job, Error: "the_disk_is_on_fire\x1b[2J" + strings.Repeat("x", 500), Detail: "whatever"}}
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Error != scanwire.ErrScannerError || res.Report != nil {
		t.Fatalf("result = %+v, want scanner_error", res)
	}
	if !strings.Contains(res.Detail, "the_disk_is_on_fire") || strings.ContainsRune(res.Detail, 0x1b) || len(res.Detail) > 200 {
		t.Errorf("detail = %q, want the code named, cut and free of control characters", res.Detail)
	}
}

func TestScanBothOrNeitherIsScannerError(t *testing.T) {
	for name, res := range map[string]scanwire.ScanResult{
		"both":    {Report: goodReport(), Error: scanwire.ErrTimeout},
		"neither": {},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := scanOnce(t, func(job string) []any {
				res.T, res.JobID = scanwire.TypeScanResult, job
				return []any{res}
			})
			if err != nil {
				t.Fatal(err)
			}
			if got.Error != scanwire.ErrScannerError || got.Report != nil {
				t.Fatalf("result = %+v, want scanner_error and no report: a result that is not one thing must never read as a clean scan", got)
			}
			if got.Detail == "" {
				t.Error("want a detail that says what was wrong")
			}
		})
	}
}

func TestScanOversizeFrameIsRefused(t *testing.T) {
	// A header that promises 33 MiB, then nothing: the server must refuse on the
	// header and never allocate or wait for the body.
	_, err := scanOnce(t, func(string) []any {
		hdr := []byte{0, 0, 0, 0}
		binary.BigEndian.PutUint32(hdr, 33<<20)
		return []any{tunneltest.RawFrame(hdr)}
	})
	if !errors.Is(err, scanwire.ErrFrameTooLarge) || !errors.Is(err, tunnel.ErrTooLarge) {
		t.Fatalf("Scan = %v, want ErrTooLarge wrapping ErrFrameTooLarge", err)
	}
}

func TestScanStreamEndingWithoutAResultIsIncomplete(t *testing.T) {
	res, err := scanOnce(t, func(job string) []any {
		return []any{scanwire.ScanProgress{T: scanwire.TypeScanProgress, JobID: job, State: scanwire.StateScanning}}
	})
	if !errors.Is(err, tunnel.ErrScanIncomplete) {
		t.Fatalf("Scan = %v, want ErrScanIncomplete", err)
	}
	if res.Report != nil || res.Error != "" {
		t.Errorf("a stream with no result produced %+v", res)
	}
}

func TestScanRefusesAFrameForAnotherJob(t *testing.T) {
	_, err := scanOnce(t, func(string) []any {
		return []any{scanwire.ScanResult{T: scanwire.TypeScanResult, JobID: "someone-else", Report: goodReport()}}
	})
	if err == nil {
		t.Fatal("Scan accepted a result for another job")
	}
}

// A negative queue position or byte count from the agent reaches the progress
// callback as zero (IN-01).
func TestScanProgressNegativesReadAsZero(t *testing.T) {
	_, _, s := scanAgent(t, scanFacts(), func(req scanwire.ScanRequest) []any {
		return []any{
			scanwire.ScanAccepted{T: scanwire.TypeScanAccepted, JobID: req.JobID, QueuePosition: -7},
			scanwire.ScanProgress{T: scanwire.TypeScanProgress, JobID: req.JobID, State: scanwire.StateQueued, QueuePosition: -3},
			scanwire.ScanProgress{T: scanwire.TypeScanProgress, JobID: req.JobID, State: scanwire.StateExporting, Bytes: -1024},
			scanwire.ScanResult{T: scanwire.TypeScanResult, JobID: req.JobID, Report: goodReport()},
		}
	}, nil)
	var got []scanwire.ScanProgress
	if _, err := s.Scan(testsupport.Context(t), scanwire.ScanRequest{JobID: "job-1", Image: "nginx:1.27"}, func(p scanwire.ScanProgress) {
		got = append(got, p)
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("progress = %+v, want three calls", got)
	}
	for i, p := range got {
		if p.QueuePosition != 0 || p.Bytes != 0 {
			t.Errorf("progress %d = %+v, want a negative position and byte count read as zero", i, p)
		}
	}
}

func TestScanIgnoresAFrameTypeItDoesNotKnow(t *testing.T) {
	res, err := scanOnce(t, func(job string) []any {
		return []any{
			map[string]any{"t": "scan_telemetry", "jobId": job},
			scanwire.ScanProgress{T: scanwire.TypeScanProgress, JobID: job, State: "defragmenting"},
			scanwire.ScanResult{T: scanwire.TypeScanResult, JobID: job, Report: goodReport()},
		}
	})
	if err != nil || res.Report == nil {
		t.Fatalf("Scan = %+v, %v; want the report after the frames it does not know", res, err)
	}
}

// checkText fails the test when s is longer than max or holds a control or a
// format character.
func checkText(t *testing.T, name, s string, max int) {
	t.Helper()
	if len(s) > max {
		t.Errorf("%s is %d bytes, want at most %d", name, len(s), max)
	}
	if strings.IndexFunc(s, unicode.IsControl) >= 0 {
		t.Errorf("%s = %q holds a control character", name, s)
	}
	if strings.IndexFunc(s, func(r rune) bool { return unicode.Is(unicode.Cf, r) }) >= 0 {
		t.Errorf("%s = %q holds a format character", name, s)
	}
}

func TestScanReportStringsAreCapped(t *testing.T) {
	long := strings.Repeat("A", 10000) + "\x1b[31m\x07"
	// A right-to-left override, a zero-width space, a left-to-right isolate and a
	// byte order mark are format characters and go too (IN-02).
	dirty := "ab\x1b[2Jcd\x00e\u202ef\u200b\u2066\ufeff"
	r := goodReport()
	r.Image = scanwire.ImageInfo{Ref: long, ConfigDigest: long, ManifestDigest: long, Platform: long}
	r.Scanner = scanwire.ScannerInfo{Name: long, Version: long}
	r.OS = &scanwire.OSInfo{Family: long, Name: long}
	r.DB.Schema = -4
	r.DurationMs = -1
	r.Stats = scanwire.Stats{BytesReceived: -1, PeakMemoryBytes: -2, PeakAnonBytes: -3, ContainerPeakBytes: -4, OOMKillDelta: -1}
	r.Findings = []scanwire.Finding{{
		ID: long, Pkg: long, PkgType: long, Installed: long, Fixed: long, Status: long, DataSource: long,
		Severity: "high" + "\x1b[31m",
		CVSS: map[string]scanwire.CVSS{
			long:  {V3Score: 7.5, V3Vector: long, V2Vector: long, V40Vector: long},
			dirty: {V3Score: 99, V2Score: -1},
		},
	}, {
		ID: "CVE-2026-\u202e1000", Pkg: "lib\u200bssl", Installed: "1.0\u2067.2", Fixed: "\ufeff1.0.3", Severity: "LOW",
	}}
	res, err := scanOnce(t, func(job string) []any {
		return []any{scanwire.ScanResult{T: scanwire.TypeScanResult, JobID: job, Report: r, Detail: long}}
	})
	if err != nil {
		t.Fatal(err)
	}
	got := res.Report
	if got == nil {
		t.Fatalf("result = %+v, want a report", res)
	}
	checkText(t, "Detail", res.Detail, scanwire.MaxDetailLen)
	checkText(t, "Image.Ref", got.Image.Ref, wire.MaxImageLen)
	checkText(t, "Image.ConfigDigest", got.Image.ConfigDigest, 80)
	checkText(t, "Image.ManifestDigest", got.Image.ManifestDigest, 80)
	checkText(t, "Image.Platform", got.Image.Platform, 64)
	checkText(t, "Scanner.Name", got.Scanner.Name, 128)
	checkText(t, "Scanner.Version", got.Scanner.Version, 128)
	checkText(t, "OS.Family", got.OS.Family, 128)
	checkText(t, "OS.Name", got.OS.Name, 128)
	f := got.Findings[0]
	checkText(t, "ID", f.ID, 128)
	checkText(t, "Pkg", f.Pkg, 256)
	checkText(t, "PkgType", f.PkgType, 32)
	checkText(t, "Installed", f.Installed, 128)
	checkText(t, "Fixed", f.Fixed, 128)
	checkText(t, "Status", f.Status, 32)
	checkText(t, "DataSource", f.DataSource, 64)
	if f.Severity != "UNKNOWN" {
		t.Errorf("severity = %q, want UNKNOWN for one that is not one of the five", f.Severity)
	}
	if len(f.CVSS) != 2 {
		t.Fatalf("cvss has %d sources, want 2", len(f.CVSS))
	}
	for k, v := range f.CVSS {
		checkText(t, "CVSS key", k, 32)
		checkText(t, "V2Vector", v.V2Vector, 128)
		checkText(t, "V3Vector", v.V3Vector, 128)
		checkText(t, "V40Vector", v.V40Vector, 128)
		if v.V3Score != 0 && v.V3Score != 7.5 || v.V2Score != 0 {
			t.Errorf("cvss scores = %+v, want 7.5 kept and a score outside 0 to 10 zeroed", v)
		}
	}
	if _, ok := f.CVSS["ab[2Jcdef"]; !ok {
		t.Errorf("cvss keys = %v, want the dirty key stripped to ab[2Jcdef", f.CVSS)
	}
	if got.DB.Schema != 0 || got.DurationMs != 0 || got.Stats.BytesReceived != 0 || got.Stats.PeakMemoryBytes != 0 ||
		got.Stats.PeakAnonBytes != 0 || got.Stats.ContainerPeakBytes != 0 {
		t.Errorf("negative numbers survived: db %+v duration %d stats %+v", got.DB, got.DurationMs, got.Stats)
	}
	if got.Stats.OOMKillDelta != -1 {
		t.Errorf("OOMKillDelta = %d, want -1 (could not be read) kept", got.Stats.OOMKillDelta)
	}
	if f2 := got.Findings[1]; f2.ID != "CVE-2026-1000" || f2.Pkg != "libssl" || f2.Installed != "1.0.2" || f2.Fixed != "1.0.3" {
		t.Errorf("finding = %+v, want its format characters removed", f2)
	}
}

func TestScanTooManyFindingsBecomesResultTooLarge(t *testing.T) {
	r := goodReport()
	r.Findings = make([]scanwire.Finding, scanwire.MaxFindings+1)
	for i := range r.Findings {
		r.Findings[i] = scanwire.Finding{ID: "CVE-1", Pkg: "p", Severity: "CRITICAL"}
	}
	r.Findings[0].Severity = "LOW"
	res, err := scanOnce(t, func(job string) []any {
		return []any{scanwire.ScanResult{T: scanwire.TypeScanResult, JobID: job, Report: r}}
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Error != scanwire.ErrResultTooLarge || res.Report != nil {
		t.Fatalf("result error %q report %v, want result_too_large and no report", res.Error, res.Report != nil)
	}
	if res.Counts == nil || res.Counts.Critical != scanwire.MaxFindings || res.Counts.Low != 1 {
		t.Errorf("counts = %+v, want the counts recomputed from the findings that were read", res.Counts)
	}
}

func TestScanCountsAreRecomputed(t *testing.T) {
	r := goodReport()
	r.Findings = []scanwire.Finding{
		{ID: "1", Severity: "CRITICAL"}, {ID: "2", Severity: "CRITICAL"}, {ID: "3", Severity: "HIGH"},
		{ID: "4", Severity: "MEDIUM"}, {ID: "5", Severity: "LOW"}, {ID: "6", Severity: "UNKNOWN"}, {ID: "7", Severity: "bogus"},
	}
	r.Counts = scanwire.Counts{Critical: 0, High: 900, Medium: -3, Low: 0, Unknown: 0} // the agent lies
	res, err := scanOnce(t, func(job string) []any {
		return []any{scanwire.ScanResult{T: scanwire.TypeScanResult, JobID: job, Report: r}}
	})
	if err != nil || res.Report == nil {
		t.Fatalf("Scan = %+v, %v; want a report", res, err)
	}
	if want := (scanwire.Counts{Critical: 2, High: 1, Medium: 1, Low: 1, Unknown: 2}); res.Report.Counts != want {
		t.Errorf("counts = %+v, want %+v", res.Report.Counts, want)
	}
}

// A report's DB build time passes through Hub.Scan unchanged (D-22): the server shows
// what the scanner read, and no frame field was added for it.
func TestScanResultKeepsTheDBBuildTime(t *testing.T) {
	t.Parallel()
	report := goodReport()
	report.DB.UpdatedAt = time.Date(2026, 12, 5, 18, 0, 0, 0, time.UTC)
	srv, c, _ := scanAgent(t, scanFacts(), func(req scanwire.ScanRequest) []any {
		return []any{scanwire.ScanResult{T: scanwire.TypeScanResult, JobID: req.JobID, Report: report}}
	}, nil)
	res, err := srv.Hub.Scan(testsupport.Context(t), c.Identity.AgentID, scanwire.ScanRequest{JobID: "job-1", Image: "nginx:1.27"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Report == nil || !res.Report.DB.UpdatedAt.Equal(report.DB.UpdatedAt) {
		t.Fatalf("the result's DB build time is %+v, want %v", res.Report, report.DB.UpdatedAt)
	}
}
