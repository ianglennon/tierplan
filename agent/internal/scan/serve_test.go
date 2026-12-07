// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/proto/scantest"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// frame is one frame the agent wrote to a stream: its type and its JSON.
type frame struct {
	typ string
	raw []byte
}

// scanClient is the server's end of one scan stream. A reader goroutine decodes
// the agent's frames into a channel, so the agent never waits on the test.
type scanClient struct {
	conn   net.Conn
	frames chan frame
	// served closes when Serve returned, which is after it detached the stream.
	served chan struct{}
}

// gate is the far side of the scanner for tests that hold jobs: the first block
// scan execs wait for release; every scan exec reports its start and the number
// of scans in flight.
type gate struct {
	mu       sync.Mutex
	n        int
	inflight int
	maxIn    int
	block    int
	started  chan int
	release  chan struct{}
	once     sync.Once
}

func newGate(block int) *gate {
	return &gate{block: block, started: make(chan int, 64), release: make(chan struct{})}
}

func (g *gate) open() { g.once.Do(func() { close(g.release) }) }

func (g *gate) maxInflight() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.maxIn
}

func (g *gate) script(f *fakeEngine) func(*execRun) int {
	return func(x *execRun) int {
		if len(x.Cmd) < 2 || x.Cmd[1] != "scan" {
			return f.wrapper(x)
		}
		g.mu.Lock()
		g.n++
		n := g.n
		g.inflight++
		g.maxIn = max(g.maxIn, g.inflight)
		g.mu.Unlock()
		defer func() {
			g.mu.Lock()
			g.inflight--
			g.mu.Unlock()
		}()
		g.started <- n
		if n <= g.block {
			select {
			case <-g.release:
			case <-x.Killed:
			}
		}
		return f.wrapper(x)
	}
}

// serveRig is a Service on the fake engine and the fake clock, with the scanner
// image on the host and no scanner container yet.
type serveRig struct {
	t    *testing.T
	eng  *fakeEngine
	svc  *Service
	clk  *fakeClock
	gate *gate
	tar  []byte
	n    int
}

// newServeRig builds the rig. block is how many scan execs the gate holds.
func newServeRig(t *testing.T, block int, mod func(*Config)) *serveRig {
	t.Helper()
	eng := newFakeEngine()
	eng.images[testRef] = pinnedImage()
	tar := scantest.FixtureTar()
	eng.images[scantest.FixtureRef] = ImageInfo{ID: scantest.FixtureIdentity(), Size: int64(len(tar)), Architecture: "amd64"}
	eng.saves[scantest.FixtureRef] = tar
	clk := newFakeClock()
	g := newGate(block)
	eng.script = g.script(eng)
	t.Cleanup(g.open)
	svc := newTestService(t, eng, func(c *Config) {
		c.Clock = clk
		if mod != nil {
			mod(c)
		}
	})
	return &serveRig{t: t, eng: eng, svc: svc, clk: clk, gate: g, tar: tar}
}

// image puts a new image on the host, its own ID and the fixture's contents, and
// returns its reference.
func (r *serveRig) image() string {
	r.t.Helper()
	r.n++
	ref := fmt.Sprintf("registry.example/app%d:1", r.n)
	r.eng.mu.Lock()
	defer r.eng.mu.Unlock()
	r.eng.images[ref] = ImageInfo{ID: fmt.Sprintf("sha256:%064x", r.n), Size: int64(len(r.tar)), Architecture: "amd64"}
	r.eng.saves[ref] = r.tar
	return ref
}

func (r *serveRig) request(id, image string) scanwire.ScanRequest {
	return scanwire.ScanRequest{T: scanwire.TypeScanRequest, V: scanwire.ProtoVersion, JobID: id, Image: image}
}

// openRaw starts Serve on one end of a pipe and returns the other end.
func (r *serveRig) openRaw() *scanClient {
	r.t.Helper()
	serverEnd, clientEnd := net.Pipe()
	c := &scanClient{conn: clientEnd, frames: make(chan frame, 256), served: make(chan struct{})}
	go func() {
		defer close(c.served)
		r.svc.Serve(r.t.Context(), serverEnd)
	}()
	go func() {
		defer close(c.frames)
		for {
			b, err := scanwire.ReadFrame(clientEnd, scanwire.MaxResultFrameBytes)
			if err != nil {
				return
			}
			typ, _ := scanwire.Peek(b)
			c.frames <- frame{typ: typ, raw: b}
		}
	}()
	r.t.Cleanup(func() { _ = clientEnd.Close() })
	return c
}

// open starts Serve and sends req on the stream.
func (r *serveRig) open(req any) *scanClient {
	r.t.Helper()
	c := r.openRaw()
	if err := scanwire.WriteFrame(c.conn, req); err != nil {
		r.t.Fatalf("send the request: %v", err)
	}
	return c
}

// next returns the agent's next frame, failing if the stream ends first. A
// closed channel yields the zero frame, which has no type.
func (c *scanClient) next(t *testing.T, what string) frame {
	t.Helper()
	f := testsupport.Await(t, what, c.frames)
	if f.typ == "" {
		t.Fatalf("the stream ended while waiting for %s", what)
	}
	return f
}

// result reads frames until the scan_result and returns it.
func (c *scanClient) result(t *testing.T) scanwire.ScanResult {
	t.Helper()
	for {
		f := c.next(t, "a scan_result")
		if f.typ != scanwire.TypeScanResult {
			continue
		}
		var res scanwire.ScanResult
		if err := json.Unmarshal(f.raw, &res); err != nil {
			t.Fatalf("decode the result: %v", err)
		}
		return res
	}
}

// accepted reads the next frame, which must be scan_accepted.
func (c *scanClient) accepted(t *testing.T) scanwire.ScanAccepted {
	t.Helper()
	f := c.next(t, "scan_accepted")
	if f.typ != scanwire.TypeScanAccepted {
		t.Fatalf("frame type = %q, want scan_accepted", f.typ)
	}
	var a scanwire.ScanAccepted
	if err := json.Unmarshal(f.raw, &a); err != nil {
		t.Fatalf("decode scan_accepted: %v", err)
	}
	return a
}

// drain reads to the end of the stream, which the agent closes after the result.
func (c *scanClient) drain(t *testing.T) []frame {
	t.Helper()
	var all []frame
	for {
		f := testsupport.Await(t, "the end of the stream", c.frames)
		if f.typ == "" {
			return all
		}
		all = append(all, f)
	}
}

// closeAndWait closes the server's end of the stream and waits for the agent to
// have dropped it.
func (c *scanClient) closeAndWait(t *testing.T) {
	t.Helper()
	_ = c.conn.Close()
	testsupport.Await(t, "Serve to return", c.served)
}

func TestServeSuccessTranscript(t *testing.T) {
	r := newServeRig(t, 0, nil)
	c := r.open(r.request("job-1", scantest.FixtureRef))

	acc := c.accepted(t)
	if acc.JobID != "job-1" || acc.QueuePosition != 0 {
		t.Errorf("scan_accepted = %+v, want job-1 at position 0", acc)
	}
	rest := c.drain(t)

	var types, states []string
	var res scanwire.ScanResult
	for _, f := range rest {
		types = append(types, f.typ)
		switch f.typ {
		case scanwire.TypeScanProgress:
			var p scanwire.ScanProgress
			if err := json.Unmarshal(f.raw, &p); err != nil {
				t.Fatalf("decode scan_progress: %v", err)
			}
			states = append(states, p.State)
		case scanwire.TypeScanResult:
			if err := json.Unmarshal(f.raw, &res); err != nil {
				t.Fatalf("decode scan_result: %v", err)
			}
		}
	}
	wantTypes := []string{
		scanwire.TypeScanProgress, scanwire.TypeScanProgress, scanwire.TypeScanProgress,
		scanwire.TypeScanResult,
	}
	if fmt.Sprint(types) != fmt.Sprint(wantTypes) {
		t.Errorf("frames after scan_accepted = %v, want %v", types, wantTypes)
	}
	wantStates := []string{scanwire.StateQueued, scanwire.StateExporting, scanwire.StateScanning}
	if fmt.Sprint(states) != fmt.Sprint(wantStates) {
		t.Errorf("progress states = %v, want %v", states, wantStates)
	}
	if res.Error != "" || res.Report == nil || res.Report.Image.Ref != scantest.FixtureRef {
		t.Fatalf("result = %+v, want a report that names the fixture", res)
	}
	if res.JobID != "job-1" {
		t.Errorf("result JobID = %q, want job-1", res.JobID)
	}
}

// noEngineCalls fails the test if the rig's engine was asked anything.
func (r *serveRig) noEngineCalls(t *testing.T, what string) {
	t.Helper()
	r.eng.mu.Lock()
	defer r.eng.mu.Unlock()
	if len(r.eng.calls) != 0 {
		t.Errorf("%s: the engine was called: %v", what, r.eng.calls)
	}
}

func TestInvalidRequestRefused(t *testing.T) {
	r := newServeRig(t, 0, nil)
	rows := []struct {
		name  string
		mod   func(*scanwire.ScanRequest)
		field string
	}{
		{"version zero", func(q *scanwire.ScanRequest) { q.V = 0 }, "v:"},
		{"empty job ID", func(q *scanwire.ScanRequest) { q.JobID = "" }, "jobId"},
		{"long job ID", func(q *scanwire.ScanRequest) { q.JobID = strings.Repeat("a", scanwire.MaxJobIDLen+1) }, "jobId"},
		{"path in job ID", func(q *scanwire.ScanRequest) { q.JobID = "../etc" }, "jobId"},
		{"space in job ID", func(q *scanwire.ScanRequest) { q.JobID = "job 1" }, "jobId"},
		{"empty image", func(q *scanwire.ScanRequest) { q.Image = "" }, "image"},
		{"upper case image", func(q *scanwire.ScanRequest) { q.Image = "UPPER" }, "image"},
		{"path-like image", func(q *scanwire.ScanRequest) { q.Image = "../x" }, "image"},
		{"option-like image", func(q *scanwire.ScanRequest) { q.Image = "--all" }, "image"},
		{"long image", func(q *scanwire.ScanRequest) { q.Image = strings.Repeat("a", 513) }, "image"},
		{"short image ID", func(q *scanwire.ScanRequest) { q.Image = "sha256:abc/def" }, "image"},
		{"one-part platform", func(q *scanwire.ScanRequest) { q.Platform = "linux" }, "platform"},
		{"upper case platform", func(q *scanwire.ScanRequest) { q.Platform = "LINUX/amd64" }, "platform"},
		{"long platform", func(q *scanwire.ScanRequest) { q.Platform = "linux/" + strings.Repeat("a", 64) }, "platform"},
		{"four-part platform", func(q *scanwire.ScanRequest) { q.Platform = "linux/arm/v7/x" }, "platform"},
		{"negative budget", func(q *scanwire.ScanRequest) { q.BudgetSeconds = -1 }, "budgetSeconds"},
		{"negative memory", func(q *scanwire.ScanRequest) { q.Limits = &scanwire.Limits{MemoryBytes: -1} }, "limits.memoryBytes"},
		{"negative CPUs", func(q *scanwire.ScanRequest) { q.Limits = &scanwire.Limits{NanoCPUs: -1} }, "limits.nanoCpus"},
		{"negative image cap", func(q *scanwire.ScanRequest) { q.Limits = &scanwire.Limits{MaxImageBytes: -1} }, "limits.maxImageBytes"},
	}
	for _, row := range rows {
		req := r.request("job-1", scantest.FixtureRef)
		row.mod(&req)
		res := r.open(req).result(t)
		if res.Error != scanwire.ErrInvalidRequest || res.Report != nil {
			t.Errorf("%s: result = %+v, want invalid_request", row.name, res)
			continue
		}
		if !strings.Contains(res.Detail, row.field) {
			t.Errorf("%s: detail = %q, want it to name %q", row.name, res.Detail, row.field)
		}
		if len(res.JobID) > scanwire.MaxJobIDLen || strings.ContainsAny(res.JobID, "/ ") {
			t.Errorf("%s: JobID %q echoed, want only a valid job ID", row.name, res.JobID)
		}
	}

	// A frame over 64 KiB is refused without being read.
	big := r.openRaw()
	hdr := make([]byte, 4)
	binary.BigEndian.PutUint32(hdr, scanwire.MaxRequestFrameBytes+1024)
	go func() { _, _ = big.conn.Write(append(hdr, make([]byte, scanwire.MaxRequestFrameBytes+1024)...)) }()
	if res := big.result(t); res.Error != scanwire.ErrInvalidRequest {
		t.Errorf("65 KiB frame: result = %+v, want invalid_request", res)
	}

	// A frame that is not JSON is refused too.
	junk := r.openRaw()
	body := []byte("not json")
	frameBytes := binary.BigEndian.AppendUint32(nil, 8) // len("not json")
	go func() { _, _ = junk.conn.Write(append(frameBytes, body...)) }()
	if res := junk.result(t); res.Error != scanwire.ErrInvalidRequest {
		t.Errorf("not JSON: result = %+v, want invalid_request", res)
	}
	r.noEngineCalls(t, "invalid requests")
}

func TestDisabledByHostRefusesEveryRequest(t *testing.T) {
	r := newServeRig(t, 0, func(c *Config) {
		c.On = false
		c.OffReason = "TIERPLAN_AGENT_READ_ONLY is set"
	})
	for _, id := range []string{"job-1", "job-2"} {
		res := r.open(r.request(id, scantest.FixtureRef)).result(t)
		if res.Error != scanwire.ErrDisabledByHost || res.Report != nil || res.JobID != id {
			t.Errorf("result = %+v, want disabled_by_host for %s", res, id)
		}
		if !strings.Contains(res.Detail, "TIERPLAN_AGENT_READ_ONLY") {
			t.Errorf("detail = %q, want the reason the host gave", res.Detail)
		}
	}
	r.noEngineCalls(t, "a host with scanning off")
	if r.eng.execCount() != 0 || r.eng.createCount() != 0 {
		t.Error("the agent started something on a host with scanning off")
	}
}

func TestRefuseServeAnswersInsecureSession(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ask := func(v any) []byte {
		serverEnd, clientEnd := net.Pipe()
		t.Cleanup(func() { _ = clientEnd.Close() })
		done := make(chan struct{})
		go func() {
			defer close(done)
			RefuseServe(serverEnd, log)
		}()
		if err := scanwire.WriteFrame(clientEnd, v); err != nil {
			t.Fatalf("send: %v", err)
		}
		b, err := scanwire.ReadFrame(clientEnd, scanwire.MaxResultFrameBytes)
		if err != nil {
			t.Fatalf("read the answer: %v", err)
		}
		testsupport.Await(t, "RefuseServe to return", done)
		return b
	}

	var res scanwire.ScanResult
	if err := json.Unmarshal(ask(scanwire.ScanRequest{T: scanwire.TypeScanRequest, V: 1, JobID: "job-1", Image: "nginx"}), &res); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if res.T != scanwire.TypeScanResult || res.Error != scanwire.ErrInsecureSession || res.JobID != "job-1" || res.Report != nil {
		t.Errorf("scan_request answer = %+v, want scan_result insecure_session for job-1", res)
	}

	var off scanwire.ScanOffResult
	if err := json.Unmarshal(ask(scanwire.ScanOff{T: scanwire.TypeScanOff, ID: "off-1"}), &off); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if off.T != scanwire.TypeScanOffResult || off.Error != scanwire.ErrInsecureSession || off.ID != "off-1" || off.Removed {
		t.Errorf("scan_off answer = %+v, want scan_off_result insecure_session and nothing removed", off)
	}
}

func TestProgressEveryFifteenSeconds(t *testing.T) {
	r := newServeRig(t, 1, nil)
	a := r.open(r.request("job-a", scantest.FixtureRef))
	testsupport.Await(t, "the first scan to start", r.gate.started)
	b := r.open(r.request("job-b", r.image()))
	b.accepted(t)

	// A reports queued then exporting, B queued: five waits of ProgressEvery are
	// armed once every frame is written (each writer re-arms after a write).
	a.accepted(t)
	a.next(t, "A queued")
	a.next(t, "A exporting")
	if f := b.next(t, "B queued"); f.typ != scanwire.TypeScanProgress {
		t.Fatalf("B first frame after accepted = %q, want progress", f.typ)
	}
	r.clk.awaitHeld(t, ProgressEvery, 5)
	r.clk.fireFor(ProgressEvery)

	f := b.next(t, "B's progress after ProgressEvery")
	var p scanwire.ScanProgress
	if err := json.Unmarshal(f.raw, &p); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if f.typ != scanwire.TypeScanProgress || p.State != scanwire.StateQueued || p.JobID != "job-b" {
		t.Errorf("frame = %s %+v, want another queued progress for job-b", f.typ, p)
	}
	if _, asked := r.clk.waits(); !slicesContains(asked, ProgressEvery) {
		t.Errorf("clock waits = %v, want ProgressEvery (%s)", asked, ProgressEvery)
	}
}

func slicesContains(ds []time.Duration, d time.Duration) bool {
	for _, x := range ds {
		if x == d {
			return true
		}
	}
	return false
}

func TestResultOverFrameCapIsResultTooLarge(t *testing.T) {
	counts := scanwire.Counts{Critical: 3, High: 5, Low: 7}
	res := scanwire.ScanResult{
		T:     scanwire.TypeScanResult,
		JobID: "job-1",
		Report: &scanwire.Report{
			V:          scanwire.ReportVersion,
			Analysable: true,
			Findings:   []scanwire.Finding{{ID: "CVE-1", Pkg: strings.Repeat("a", scanwire.MaxResultFrameBytes+1)}},
			Counts:     counts,
		},
	}
	var out bytes.Buffer
	if err := writeResult(&out, res); err != nil {
		t.Fatalf("writeResult: %v", err)
	}
	body, err := scanwire.ReadFrame(&out, scanwire.MaxResultFrameBytes)
	if err != nil {
		t.Fatalf("read the frame: %v", err)
	}
	var got scanwire.ScanResult
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Error != scanwire.ErrResultTooLarge || got.Report != nil || got.JobID != "job-1" {
		t.Errorf("result = %+v, want result_too_large without a report", got)
	}
	if got.Counts == nil || *got.Counts != counts {
		t.Errorf("Counts = %+v, want %+v kept", got.Counts, counts)
	}
}

// recConn records every SetWriteDeadline.
type recConn struct {
	net.Conn
	mu        sync.Mutex
	deadlines []time.Time
}

func (c *recConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadlines = append(c.deadlines, t)
	c.mu.Unlock()
	return c.Conn.SetWriteDeadline(t)
}

func TestFramesAreWrittenInChunksWithARenewedDeadline(t *testing.T) {
	serverEnd, clientEnd := net.Pipe()
	total := make(chan int64, 1)
	go func() {
		n, _ := io.Copy(io.Discard, clientEnd)
		total <- n
	}()
	rec := &recConn{Conn: serverEnd}
	res := scanwire.ScanResult{
		T:     scanwire.TypeScanResult,
		JobID: "job-1",
		Report: &scanwire.Report{
			V:        scanwire.ReportVersion,
			Findings: []scanwire.Finding{{ID: "CVE-1", Pkg: strings.Repeat("a", 600<<10)}},
		},
	}
	if err := writeResult(&chunkedWriter{c: rec}, res); err != nil {
		t.Fatalf("writeResult: %v", err)
	}
	_ = serverEnd.Close()
	n := testsupport.Await(t, "the reader to see the whole frame", total)

	want := int((n + writeChunk - 1) / writeChunk)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if want < 3 {
		t.Fatalf("the frame is %d bytes, want it to span at least three chunks", n)
	}
	if len(rec.deadlines) != want {
		t.Fatalf("write deadlines set = %d, want %d: one per %d-byte piece of %d bytes", len(rec.deadlines), want, writeChunk, n)
	}
	for i, d := range rec.deadlines {
		if d.IsZero() {
			t.Errorf("deadline %d is zero, want one set for the piece", i)
		}
		if i > 0 && d.Before(rec.deadlines[i-1]) {
			t.Errorf("deadline %d = %v is before deadline %d = %v, want each renewed", i, d, i-1, rec.deadlines[i-1])
		}
	}
}

// inventoryFrames splits the frames after a result into chunks and the end frame.
func inventoryFrames(t *testing.T, frames []frame) (chunks []scanwire.ScanInventoryChunk, end *scanwire.ScanInventoryEnd, other []string) {
	t.Helper()
	for _, f := range frames {
		switch f.typ {
		case scanwire.TypeScanInventoryChunk:
			var c scanwire.ScanInventoryChunk
			if err := json.Unmarshal(f.raw, &c); err != nil {
				t.Fatalf("decode a chunk: %v", err)
			}
			chunks = append(chunks, c)
		case scanwire.TypeScanInventoryEnd:
			var e scanwire.ScanInventoryEnd
			if err := json.Unmarshal(f.raw, &e); err != nil {
				t.Fatalf("decode the end frame: %v", err)
			}
			end = &e
		default:
			other = append(other, f.typ)
		}
	}
	return chunks, end, other
}

// afterResult returns the frames that come after the scan_result and the result.
func afterResult(t *testing.T, all []frame) (scanwire.ScanResult, []frame) {
	t.Helper()
	for i, f := range all {
		if f.typ != scanwire.TypeScanResult {
			continue
		}
		var res scanwire.ScanResult
		if err := json.Unmarshal(f.raw, &res); err != nil {
			t.Fatalf("decode the result: %v", err)
		}
		return res, all[i+1:]
	}
	t.Fatal("no scan_result on the stream")
	return scanwire.ScanResult{}, nil
}

func TestServeInventoryFramesFollowTheResult(t *testing.T) {
	cases := map[string]int{
		"one byte":                       1,
		"2 MiB and one byte":             2<<20 + 1,
		"8 MiB, the cap (8 full chunks)": scanwire.MaxInventoryBytes,
	}
	for name, size := range cases {
		t.Run(name, func(t *testing.T) {
			r := newServeRig(t, 0, nil)
			inv := patterned(size)
			r.eng.script = r.eng.twoStepWrapper(withInventory(inv))
			c := r.open(r.request("job-1", scantest.FixtureRef))
			c.accepted(t)
			res, rest := afterResult(t, c.drain(t))
			if res.Report == nil || res.InventorySize != int64(size) {
				t.Fatalf("result = %+v, want a report and InventorySize %d", res, size)
			}
			chunks, end, other := inventoryFrames(t, rest)
			if len(other) != 0 {
				t.Errorf("frames after the result include %v, want only inventory frames", other)
			}
			wantChunks := (size + scanwire.MaxInventoryChunkFromAgent - 1) / scanwire.MaxInventoryChunkFromAgent
			if len(chunks) != wantChunks {
				t.Fatalf("%d chunks, want %d", len(chunks), wantChunks)
			}
			var got []byte
			for i, ch := range chunks {
				if ch.Seq != i || ch.JobID != "job-1" || len(ch.Data) == 0 || len(ch.Data) > scanwire.MaxInventoryChunkFromAgent {
					t.Fatalf("chunk %d = seq %d job %q with %d bytes", i, ch.Seq, ch.JobID, len(ch.Data))
				}
				got = append(got, ch.Data...)
			}
			if !bytes.Equal(got, inv) {
				t.Error("the chunks do not add up to the inventory")
			}
			sum := sha256.Sum256(inv)
			if end == nil || end.Size != int64(size) || end.SHA256 != hex.EncodeToString(sum[:]) || end.JobID != "job-1" {
				t.Errorf("end frame = %+v, want size %d and the inventory's sha256", end, size)
			}
		})
	}
}

func TestServeSendsNoInventoryFrameWhenThereIsNone(t *testing.T) {
	r := newServeRig(t, 0, nil) // the default wrapper prints no inventory section
	c := r.open(r.request("job-1", scantest.FixtureRef))
	c.accepted(t)
	res, rest := afterResult(t, c.drain(t))
	if res.Report == nil || res.InventorySize != 0 || len(rest) != 0 {
		t.Fatalf("result = %+v with %d frames after it, want a report with no InventorySize and nothing after", res, len(rest))
	}
}

func TestServeSendsNoInventoryWithAnErrorResult(t *testing.T) {
	r := newServeRig(t, 0, nil)
	inv := patterned(1024)
	r.eng.script = r.eng.twoStepWrapper(func() []byte {
		h := scanwire.FormatInventoryHeader(scanwire.InventoryHeader{V: 1, Size: int64(len(inv)), SHA256: strings.Repeat("0", 64)})
		return slices.Concat(h, inv, []byte(sbomReport))
	})
	c := r.open(r.request("job-1", scantest.FixtureRef))
	c.accepted(t)
	res, rest := afterResult(t, c.drain(t))
	if res.Error != scanwire.ErrScannerError || res.InventorySize != 0 || len(rest) != 0 {
		t.Fatalf("result = %+v with %d frames after it, want scanner_error and no inventory", res, len(rest))
	}
}

func TestServeSendsNoInventoryWhenTheResultIsTooLarge(t *testing.T) {
	var buf bytes.Buffer
	res := scanwire.ScanResult{T: scanwire.TypeScanResult, JobID: "j", Report: &scanwire.Report{Findings: make([]scanwire.Finding, 0)}}
	// A report whose frame passes the 32 MiB cap becomes result_too_large.
	big := strings.Repeat("a", scanwire.MaxResultFrameBytes)
	res.Report.Image.Ref = big
	if err := writeScanResult(&buf, res, patterned(10)); err != nil {
		t.Fatalf("writeScanResult: %v", err)
	}
	body, err := scanwire.ReadFrame(&buf, scanwire.MaxResultFrameBytes)
	if err != nil {
		t.Fatalf("read the frame: %v", err)
	}
	var got scanwire.ScanResult
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Error != scanwire.ErrResultTooLarge || got.InventorySize != 0 || buf.Len() != 0 {
		t.Errorf("result = %+v with %d bytes after it, want result_too_large and no inventory", got, buf.Len())
	}
}
