// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"encoding/json"
	"fmt"
	"net"
	"sync"
	"testing"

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

// open starts Serve on one end of a pipe and sends req on the other.
func (r *serveRig) open(req any) *scanClient {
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
	if err := scanwire.WriteFrame(clientEnd, req); err != nil {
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
