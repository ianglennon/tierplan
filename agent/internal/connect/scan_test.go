// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package connect

import (
	"context"
	"encoding/json"
	"net"
	"reflect"
	"sync"
	"testing"

	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
)

// stubScan is a ScanService that records the streams it was handed and answers each
// with one scan_result.
type stubScan struct {
	mu     sync.Mutex
	served []scanwire.ScanRequest
	facts  *wire.ScanFacts
}

func (s *stubScan) Facts() *wire.ScanFacts { return s.facts }

func (s *stubScan) Serve(_ context.Context, st net.Conn) {
	defer func() { _ = st.Close() }()
	body, err := scanwire.ReadFrame(st, scanwire.MaxRequestFrameBytes)
	if err != nil {
		return
	}
	var req scanwire.ScanRequest
	_ = json.Unmarshal(body, &req)
	s.mu.Lock()
	s.served = append(s.served, req)
	s.mu.Unlock()
	_ = scanwire.WriteFrame(st, scanwire.ScanResult{T: scanwire.TypeScanResult, JobID: req.JobID, Error: scanwire.ErrScannerError})
}

func (s *stubScan) servedRequests() []scanwire.ScanRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]scanwire.ScanRequest(nil), s.served...)
}

func scanRequestFrame(jobID string) scanwire.ScanRequest {
	return scanwire.ScanRequest{T: scanwire.TypeScanRequest, V: 1, JobID: jobID, Image: "alpine:3.20"}
}

func scanResultOf(t *testing.T, frames [][]byte) scanwire.ScanResult {
	t.Helper()
	if len(frames) != 1 {
		t.Fatalf("the agent wrote %d frames on the scan stream, want exactly one", len(frames))
	}
	var res scanwire.ScanResult
	if err := json.Unmarshal(frames[0], &res); err != nil || res.T != scanwire.TypeScanResult {
		t.Fatalf("frame %s is not a scan_result (%v)", frames[0], err)
	}
	return res
}

func TestScanStreamIsServedOnAVerifiedSession(t *testing.T) {
	svc := &stubScan{facts: &wire.ScanFacts{V: wire.ScanProtoVersion}}
	f := newFakeServerTLS(t, func(int, wire.Auth) reply {
		return reply{scanFrames: []any{scanRequestFrame("job-1")}}
	})
	startAgent(t, Config{URL: f.url(), JoinToken: "tpjt_x", StateDir: t.TempDir(), InstallPins: []string{serverPin(f)}, Scan: svc}, fastEnv())

	res := scanResultOf(t, testsupport.Await(t, "the agent's answer on the scan stream", f.scanned))
	if res.JobID != "job-1" || res.Error != scanwire.ErrScannerError {
		t.Fatalf("the scan service's answer did not reach the server: %+v", res)
	}
	if got := svc.servedRequests(); len(got) != 1 || got[0].JobID != "job-1" || got[0].Image != "alpine:3.20" {
		t.Fatalf("the scan service was handed %+v, want the request after the kind byte", got)
	}
}

func TestScanStreamOnAnUnverifiedSessionIsRefused(t *testing.T) {
	svc := &stubScan{facts: &wire.ScanFacts{V: wire.ScanProtoVersion}}
	f := newFakeServer(t, func(int, wire.Auth) reply {
		return reply{scanFrames: []any{scanRequestFrame("job-2")}}
	})
	startAgent(t, Config{URL: f.url(), JoinToken: "tpjt_x", StateDir: t.TempDir(), HTTPClient: unverifiedClient(), Scan: svc}, fastEnv())

	res := scanResultOf(t, testsupport.Await(t, "the agent's answer on the scan stream", f.scanned))
	if res.JobID != "job-2" || res.Error != scanwire.ErrInsecureSession {
		t.Fatalf("result = %+v, want insecure_session for job-2", res)
	}
	f.heartbeatsAfterWelcome(t, 1)
	if got := svc.servedRequests(); len(got) != 0 {
		t.Fatalf("the scan service ran on an unverified session: %+v", got)
	}
}

func TestHelloCarriesScanFacts(t *testing.T) {
	want := &wire.ScanFacts{
		V: wire.ScanProtoVersion, Scanner: "trivy", ScannerVersion: "9.9.9", DB: wire.ScanDBPresent,
		State: wire.ScanStateIdle, Container: true, Volume: true,
		Limits: wire.ScanLimits{MemoryBytes: 1 << 30, NanoCPUs: 1_000_000_000},
	}
	f := newFakeServer(t, func(int, wire.Auth) reply { return reply{} })
	startAgent(t, Config{URL: f.url(), JoinToken: "tpjt_x", Scan: &stubScan{facts: want}}, fastEnv())
	a, _ := f.authN(t, 1)
	if !reflect.DeepEqual(a.Facts.Scan, want) {
		t.Fatalf("hello facts.scan = %+v, want %+v", a.Facts.Scan, want)
	}
}

func TestNoScanServiceMeansNoScanFacts(t *testing.T) {
	f := newFakeServerTLS(t, func(int, wire.Auth) reply {
		return reply{scanFrames: []any{scanRequestFrame("job-3")}}
	})
	startAgent(t, Config{URL: f.url(), JoinToken: "tpjt_x", StateDir: t.TempDir(), InstallPins: []string{serverPin(f)}}, fastEnv())
	a, _ := f.authN(t, 1)
	if a.Facts.Scan != nil {
		t.Fatalf("hello facts.scan = %+v, want none without a scan service", a.Facts.Scan)
	}
	if got := testsupport.Await(t, "the scan stream to end", f.scanned); len(got) != 0 {
		t.Fatalf("an agent without a scan service answered a scan stream: %q", got)
	}
}
