// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package connect

import (
	"context"
	"encoding/json"
	"net"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/proto/dbwire"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
)

// stubScan is a ScanService that records the streams it was handed and answers each
// with one scan_result.
type stubScan struct {
	mu     sync.Mutex
	served []scanwire.ScanRequest
	offers []dbwire.Offer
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

// ServeDB records the offer on the stream and answers it with db_err busy.
func (s *stubScan) ServeDB(_ context.Context, st net.Conn) {
	defer func() { _ = st.Close() }()
	body, err := dbwire.ReadFrame(st, dbwire.MaxControlFrameBytes)
	if err != nil {
		return
	}
	var offer dbwire.Offer
	_ = json.Unmarshal(body, &offer)
	s.mu.Lock()
	s.offers = append(s.offers, offer)
	s.mu.Unlock()
	_ = dbwire.WriteFrame(st, dbwire.Err{T: dbwire.TypeErr, Code: dbwire.ErrBusy})
}

func (s *stubScan) servedOffers() []dbwire.Offer {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]dbwire.Offer(nil), s.offers...)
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

func dbOfferFrame() dbwire.Offer {
	return dbwire.Offer{
		T: dbwire.TypeOffer, V: dbwire.ProtoVersion, Schema: 2,
		Digest: "sha256:" + strings.Repeat("ab", 32), Size: 4096,
		BuiltAt: time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC),
	}
}

// dbErrOf decodes the one frame the agent wrote on a DB stream, which must be a db_err.
func dbErrOf(t *testing.T, frames [][]byte) dbwire.Err {
	t.Helper()
	if len(frames) != 1 {
		t.Fatalf("the agent wrote %d frames on the DB stream, want exactly one", len(frames))
	}
	var e dbwire.Err
	if err := json.Unmarshal(frames[0], &e); err != nil || e.T != dbwire.TypeErr {
		t.Fatalf("frame %s is not a db_err (%v)", frames[0], err)
	}
	return e
}

func TestDBStreamIsServedOnAVerifiedSession(t *testing.T) {
	svc := &stubScan{facts: &wire.ScanFacts{V: wire.ScanProtoVersion}}
	f := newFakeServerTLS(t, func(int, wire.Auth) reply {
		return reply{dbFrames: []any{dbOfferFrame()}}
	})
	startAgent(t, Config{URL: f.url(), JoinToken: "tpjt_x", StateDir: t.TempDir(), InstallPins: []string{serverPin(f)}, Scan: svc}, fastEnv())

	e := dbErrOf(t, testsupport.Await(t, "the agent's answer on the DB stream", f.dbAnswered))
	if e.Code != dbwire.ErrBusy {
		t.Fatalf("db_err = %+v, want the stub service's busy", e)
	}
	got := svc.servedOffers()
	if len(got) != 1 || got[0].Digest != dbOfferFrame().Digest || got[0].Size != 4096 {
		t.Fatalf("the scan service was handed %+v, want the offer after the kind byte", got)
	}
}

func TestDBStreamOnAnUnverifiedSessionIsRefused(t *testing.T) {
	svc := &stubScan{facts: &wire.ScanFacts{V: wire.ScanProtoVersion}}
	f := newFakeServer(t, func(int, wire.Auth) reply {
		return reply{dbFrames: []any{dbOfferFrame()}}
	})
	startAgent(t, Config{URL: f.url(), JoinToken: "tpjt_x", StateDir: t.TempDir(), HTTPClient: unverifiedClient(), Scan: svc}, fastEnv())

	e := dbErrOf(t, testsupport.Await(t, "the agent's answer on the DB stream", f.dbAnswered))
	if e.Code != dbwire.ErrInsecureSession {
		t.Fatalf("db_err = %+v, want insecure_session", e)
	}
	f.heartbeatsAfterWelcome(t, 1)
	if got := svc.servedOffers(); len(got) != 0 {
		t.Fatalf("the scan service ran on an unverified session: %+v", got)
	}
}

func TestNoScanServiceClosesADBStream(t *testing.T) {
	f := newFakeServerTLS(t, func(int, wire.Auth) reply {
		return reply{dbFrames: []any{dbOfferFrame()}}
	})
	startAgent(t, Config{URL: f.url(), JoinToken: "tpjt_x", StateDir: t.TempDir(), InstallPins: []string{serverPin(f)}}, fastEnv())
	if got := testsupport.Await(t, "the DB stream to end", f.dbAnswered); len(got) != 0 {
		t.Fatalf("an agent without a scan service answered a DB stream: %q", got)
	}
}
