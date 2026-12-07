// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/yamux"

	"github.com/ianglennon/tierplan/agent/internal/scan/pin"
	"github.com/ianglennon/tierplan/proto/scantest"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

const (
	rematchDigest   = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	rematchPlatform = "linux/arm64/v8"
)

// rematchPin makes the agent's pinned scanner one whose wrapper can re-match.
func rematchPin(c *Config) {
	p := *c.Pin
	p.WrapperProto = pin.WrapperProtoRematch
	c.Pin = &p
}

// gzipOf is the stored form of an inventory.
func gzipOf(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		t.Fatalf("gzip: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

// rematchRun is what the fake rematch wrapper saw.
type rematchRun struct {
	mu    sync.Mutex
	cmds  [][]string
	stdin [][]byte
}

func (r *rematchRun) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.cmds)
}

// rematchWrapper is the far side of the wrapper's rematch subcommand: it takes the
// gzip inventory from stdin, checks it against --size and --sha256 as the real one
// does, and prints the canned report for the canned inventory. Every other command
// is the default wrapper's.
func (f *fakeEngine) rematchWrapper(run *rematchRun) func(*execRun) int {
	return func(x *execRun) int {
		if len(x.Cmd) < 2 || x.Cmd[1] != "rematch" {
			return f.wrapper(x)
		}
		writeLine(x.Stderr, scanwire.StartPrefix, scanwire.Start{V: 1})
		b, _ := io.ReadAll(x.Stdin)
		run.mu.Lock()
		run.cmds = append(run.cmds, slices.Clone(x.Cmd))
		run.stdin = append(run.stdin, b)
		run.mu.Unlock()
		sum := sha256.Sum256(b)
		if cmdFlag(x.Cmd, "--size") != strconv.Itoa(len(b)) || cmdFlag(x.Cmd, "--sha256") != hex.EncodeToString(sum[:]) {
			writeLine(x.Stderr, scanwire.TrailerPrefix, scanwire.Trailer{V: 1, Exit: 2, Error: scanwire.ErrInvalidRequest})
			return 2
		}
		zr, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return 2
		}
		inv, _ := io.ReadAll(zr)
		rep, ok := scantest.ReportForInventory(inv)
		if !ok {
			return 2
		}
		_, _ = x.Stdout.Write(rep)
		writeLine(x.Stderr, scanwire.TrailerPrefix, scanwire.Trailer{V: 1, Bytes: int64(len(b)), DBSchema: 2, DBUpdatedAt: "2026-11-30T18:59:40Z"})
		return 0
	}
}

func rematchRequest(id string, inv []byte, mod func(*scanwire.ScanRequest)) scanwire.ScanRequest {
	req := scanwire.ScanRequest{
		T: scanwire.TypeScanRequest, V: scanwire.ProtoVersion, JobID: id, Mode: scanwire.ModeRematch,
		ConfigDigest: rematchDigest, Platform: rematchPlatform, InventorySize: int64(len(inv)),
	}
	if mod != nil {
		mod(&req)
	}
	return req
}

// sendInventory writes inv as chunks of chunk bytes and the end frame, the way the
// server does. It stops at the first write error: an agent that refused has gone.
func sendInventory(c *scanClient, jobID string, inv []byte, chunk int) {
	seq := 0
	for rest := inv; len(rest) > 0; seq++ {
		n := min(len(rest), chunk)
		if err := scanwire.WriteFrame(c.conn, scanwire.ScanInventoryChunk{T: scanwire.TypeScanInventoryChunk, JobID: jobID, Seq: seq, Data: rest[:n]}); err != nil {
			return
		}
		rest = rest[n:]
	}
	sum := sha256.Sum256(inv)
	_ = scanwire.WriteFrame(c.conn, scanwire.ScanInventoryEnd{T: scanwire.TypeScanInventoryEnd, JobID: jobID, Size: int64(len(inv)), SHA256: hex.EncodeToString(sum[:])})
}

func TestRematchServe(t *testing.T) {
	r := newServeRig(t, 0, rematchPin)
	run := &rematchRun{}
	r.eng.script = r.eng.rematchWrapper(run)
	inv := gzipOf(t, scantest.FixtureInventory())

	c := r.openRaw()
	if err := scanwire.WriteFrame(c.conn, rematchRequest("rm-1", inv, nil)); err != nil {
		t.Fatalf("send the request: %v", err)
	}
	// Three chunks and the end frame.
	go sendInventory(c, "rm-1", inv, len(inv)/3+1)

	acc := c.accepted(t)
	if acc.JobID != "rm-1" {
		t.Errorf("scan_accepted = %+v, want rm-1", acc)
	}
	var states []string
	var res scanwire.ScanResult
	for _, f := range c.drain(t) {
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
		default:
			t.Errorf("unexpected frame %q", f.typ)
		}
	}
	if want := []string{scanwire.StateQueued, scanwire.StateScanning}; fmt.Sprint(states) != fmt.Sprint(want) {
		t.Errorf("progress states = %v, want %v: queued then scanning, no exporting", states, want)
	}
	if res.Error != "" || res.Report == nil || res.JobID != "rm-1" || res.InventorySize != 0 {
		t.Fatalf("result = %+v, want a report for rm-1 and no inventory behind it", res)
	}
	// The key is the request's, not anything in the report the scanner printed.
	if got := res.Report.Image; got.ConfigDigest != rematchDigest || got.Platform != rematchPlatform {
		t.Errorf("Image = %+v, want the request's config digest and platform", got)
	}
	if res.Report.DB.Schema != 2 || len(res.Report.Findings) == 0 {
		t.Errorf("report DB %+v with %d findings, want the scanner's DB and findings", res.Report.DB, len(res.Report.Findings))
	}

	// One exec of the rematch subcommand with the bytes on stdin.
	if run.count() != 1 {
		t.Fatalf("rematch execs = %d, want 1", run.count())
	}
	cmd, stdin := run.cmds[0], run.stdin[0]
	sum := sha256.Sum256(inv)
	if cmd[0] != scannerBinary || cmd[1] != "rematch" ||
		!strings.HasPrefix(cmdFlag(cmd, "--job"), "j-") || strings.Contains(strings.Join(cmd, " "), "rm-1") ||
		cmdFlag(cmd, "--size") != strconv.Itoa(len(inv)) || cmdFlag(cmd, "--sha256") != hex.EncodeToString(sum[:]) ||
		cmdFlag(cmd, "--db-schema") != "2" || cmdFlag(cmd, "--budget") == "" {
		t.Errorf("cmd = %v, want rematch with the agent's own job name, budget, size, sha256 and DB schema", cmd)
	}
	if !bytes.Equal(stdin, inv) {
		t.Errorf("the wrapper read %d bytes on stdin, want the %d sent", len(stdin), len(inv))
	}

	// No image was touched.
	r.eng.mu.Lock()
	defer r.eng.mu.Unlock()
	if len(r.eng.saveCalls) != 0 {
		t.Errorf("ImageSave calls = %d, want 0", len(r.eng.saveCalls))
	}
	// The one ImageInspect is the scanner image's, from making the container ready;
	// a scan makes a second for the image it exports.
	inspects := 0
	for _, m := range r.eng.calls {
		if m == "ImageInspect" {
			inspects++
		}
		if m == "ImageSave" {
			t.Errorf("the engine was asked to export an image: %v", r.eng.calls)
		}
	}
	if inspects != 1 {
		t.Errorf("ImageInspect calls = %d, want 1 (the scanner image's): %v", inspects, r.eng.calls)
	}
}

func TestRematchRefuses(t *testing.T) {
	inv := gzipOf(t, scantest.FixtureInventory())
	over := bytes.Repeat([]byte{7}, scanwire.MaxInventoryChunkToAgent+1)
	chunk := func(jobID string, seq int, data []byte) any {
		return scanwire.ScanInventoryChunk{T: scanwire.TypeScanInventoryChunk, JobID: jobID, Seq: seq, Data: data}
	}
	end := func(jobID string, size int64, data []byte) any {
		sum := sha256.Sum256(data)
		return scanwire.ScanInventoryEnd{T: scanwire.TypeScanInventoryEnd, JobID: jobID, Size: size, SHA256: hex.EncodeToString(sum[:])}
	}
	ten := inv[:10]
	cases := map[string]struct {
		mod    func(*scanwire.ScanRequest)
		frames []any
		detail string
	}{
		// The request itself is wrong: refused before any inventory is read.
		"an image reference":                 {mod: func(q *scanwire.ScanRequest) { q.Image = scantest.FixtureRef }, detail: "image"},
		"a config digest that is not sha256": {mod: func(q *scanwire.ScanRequest) { q.ConfigDigest = "sha256:zz" }, detail: "configDigest"},
		"no config digest":                   {mod: func(q *scanwire.ScanRequest) { q.ConfigDigest = "" }, detail: "configDigest"},
		"no platform":                        {mod: func(q *scanwire.ScanRequest) { q.Platform = "" }, detail: "platform"},
		"a platform that is not os/arch":     {mod: func(q *scanwire.ScanRequest) { q.Platform = "Linux" }, detail: "platform"},
		"an inventory size of zero":          {mod: func(q *scanwire.ScanRequest) { q.InventorySize = 0 }, detail: "inventorySize"},
		"an inventory size over the cap":     {mod: func(q *scanwire.ScanRequest) { q.InventorySize = scanwire.MaxInventoryBytes + 1 }, detail: "inventorySize"},
		"another mode":                       {mod: func(q *scanwire.ScanRequest) { q.Mode = "bogus" }, detail: "mode"},
		// The inventory is wrong.
		"a chunk of 32 KiB and one byte": {
			mod:    func(q *scanwire.ScanRequest) { q.InventorySize = int64(len(over)) },
			frames: []any{chunk("rm-1", 0, over)},
			detail: "over the 32768 byte cap",
		},
		"a first chunk with Seq 1": {
			frames: []any{chunk("rm-1", 1, inv)},
			detail: "out of order",
		},
		"a chunk repeated": {
			mod:    func(q *scanwire.ScanRequest) { q.InventorySize = 20 },
			frames: []any{chunk("rm-1", 0, ten), chunk("rm-1", 0, ten)},
			detail: "out of order",
		},
		"an empty chunk": {
			frames: []any{chunk("rm-1", 0, nil)},
			detail: "empty",
		},
		"a chunk of another job": {
			frames: []any{chunk("other", 0, inv)},
			detail: "another job",
		},
		"more bytes than announced": {
			mod:    func(q *scanwire.ScanRequest) { q.InventorySize = 5 },
			frames: []any{chunk("rm-1", 0, ten)},
			detail: "longer than",
		},
		"the end frame before Size bytes": {
			frames: []any{chunk("rm-1", 0, ten), end("rm-1", int64(len(inv)), ten)},
			detail: "end frame came after 10",
		},
		"an end frame with another size": {
			frames: []any{chunk("rm-1", 0, inv), end("rm-1", int64(len(inv))+1, inv)},
			detail: "end frame says",
		},
		"an end frame with another sha256": {
			frames: []any{chunk("rm-1", 0, inv), end("rm-1", int64(len(inv)), []byte("other"))},
			detail: "SHA-256",
		},
		"a frame that is no chunk or end": {
			frames: []any{scanwire.ScanProgress{T: scanwire.TypeScanProgress, JobID: "rm-1", State: scanwire.StateQueued}},
			detail: "neither a chunk nor an end",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := newServeRig(t, 0, rematchPin)
			run := &rematchRun{}
			r.eng.script = r.eng.rematchWrapper(run)
			c := r.openRaw()
			if err := scanwire.WriteFrame(c.conn, rematchRequest("rm-1", inv, tc.mod)); err != nil {
				t.Fatalf("send the request: %v", err)
			}
			go func() {
				for _, f := range tc.frames {
					if scanwire.WriteFrame(c.conn, f) != nil {
						return
					}
				}
			}()
			res := c.result(t)
			if res.Error != scanwire.ErrInvalidRequest || res.Report != nil {
				t.Fatalf("result = %+v, want invalid_request", res)
			}
			if !strings.Contains(res.Detail, tc.detail) {
				t.Errorf("detail = %q, want it to say %q", res.Detail, tc.detail)
			}
			c.closeAndWait(t)
			if run.count() != 0 {
				t.Errorf("the wrapper ran %d times, want none", run.count())
			}
			r.noEngineCalls(t, name)
		})
	}
}

// The largest inventory goes over in 32 KiB chunks, 256 of them, and is re-matched.
func TestRematchTakesTheLargestInventoryInFullChunks(t *testing.T) {
	r := newServeRig(t, 0, rematchPin)
	run := &rematchRun{}
	r.eng.script = func(x *execRun) int {
		if len(x.Cmd) > 1 && x.Cmd[1] == "rematch" {
			// The bytes are opaque here: the canned report stands in for the scanner's.
			writeLine(x.Stderr, scanwire.StartPrefix, scanwire.Start{V: 1})
			b, _ := io.ReadAll(x.Stdin)
			run.mu.Lock()
			run.cmds, run.stdin = append(run.cmds, slices.Clone(x.Cmd)), append(run.stdin, b)
			run.mu.Unlock()
			rep, _ := scantest.ReportForInventory(scantest.FixtureInventory())
			_, _ = x.Stdout.Write(rep)
			writeLine(x.Stderr, scanwire.TrailerPrefix, scanwire.Trailer{V: 1, Bytes: int64(len(b)), DBSchema: 2, DBUpdatedAt: "2026-11-30T18:59:40Z"})
			return 0
		}
		return r.eng.wrapper(x)
	}
	inv := patterned(scanwire.MaxInventoryBytes)
	c := r.openRaw()
	if err := scanwire.WriteFrame(c.conn, rematchRequest("rm-1", inv, nil)); err != nil {
		t.Fatalf("send the request: %v", err)
	}
	go sendInventory(c, "rm-1", inv, scanwire.MaxInventoryChunkToAgent)
	c.accepted(t)
	res := c.result(t)
	if res.Error != "" || res.Report == nil {
		t.Fatalf("result = %+v, want a report", res)
	}
	if run.count() != 1 || !bytes.Equal(run.stdin[0], inv) {
		t.Fatalf("the wrapper ran %d times; stdin matched: %v", run.count(), run.count() == 1 && bytes.Equal(run.stdin[0], inv))
	}
}

// A rematch that the wrapper ends with a trailer error is that error, and the
// inventory is not reported as a failed image export.
func TestRematchWrapperErrorIsTheTrailersCode(t *testing.T) {
	r := newServeRig(t, 0, rematchPin)
	r.eng.script = func(x *execRun) int {
		if len(x.Cmd) > 1 && x.Cmd[1] == "rematch" {
			writeLine(x.Stderr, scanwire.StartPrefix, scanwire.Start{V: 1})
			_, _ = io.Copy(io.Discard, x.Stdin)
			writeLine(x.Stderr, scanwire.TrailerPrefix, scanwire.Trailer{V: 1, Exit: 3, Error: scanwire.ErrDBMissing})
			return 3
		}
		return r.eng.wrapper(x)
	}
	inv := gzipOf(t, scantest.FixtureInventory())
	c := r.openRaw()
	if err := scanwire.WriteFrame(c.conn, rematchRequest("rm-1", inv, nil)); err != nil {
		t.Fatalf("send the request: %v", err)
	}
	go sendInventory(c, "rm-1", inv, scanwire.MaxInventoryChunkToAgent)
	c.accepted(t)
	if res := c.result(t); res.Error != scanwire.ErrDBMissing || res.Report != nil {
		t.Fatalf("result = %+v, want db_missing", res)
	}
}

// An agent whose scanner image has no rematch subcommand refuses a rematch before
// it reads an inventory or touches the engine, and says why.
func TestRematchRefusedWhenTheScannerCannotRematch(t *testing.T) {
	inv := gzipOf(t, scantest.FixtureInventory())
	for name, mod := range map[string]func(*Config){
		"a pin with no wrapperProto": nil,
		"a pin with wrapperProto 1":  func(c *Config) { p := *c.Pin; p.WrapperProto = pin.WrapperProtoScan; c.Pin = &p },
	} {
		t.Run(name, func(t *testing.T) {
			r := newServeRig(t, 0, mod)
			run := &rematchRun{}
			r.eng.script = r.eng.rematchWrapper(run)
			c := r.openRaw()
			if err := scanwire.WriteFrame(c.conn, rematchRequest("rm-1", inv, nil)); err != nil {
				t.Fatalf("send the request: %v", err)
			}
			go sendInventory(c, "rm-1", inv, scanwire.MaxInventoryChunkToAgent)
			res := c.result(t)
			if res.Error != scanwire.ErrInvalidRequest || res.Detail != "this agent's scanner cannot re-match" {
				t.Fatalf("result = %+v, want invalid_request: this agent's scanner cannot re-match", res)
			}
			c.closeAndWait(t)
			if run.count() != 0 {
				t.Errorf("the wrapper ran %d times, want none", run.count())
			}
			r.noEngineCalls(t, name)
		})
	}
}

// A rematch the agent refuses before it reads the inventory still reads the
// inventory off the stream, so the server's write of it finishes and the server
// reads the refusal (WR-01). The test runs over yamux, where a stream that is closed
// unread sends no window update and the sender's write stops at the 256 KiB window;
// a pipe, where a closed end fails the write, cannot show that. The inventory is
// 1 MiB, four windows.
func TestRematchRefusalOverAYamuxWindowIsRead(t *testing.T) {
	inv := bytes.Repeat([]byte{0x5a}, 1<<20)
	cases := map[string]struct {
		mod    func(*Config)
		req    func(*scanwire.ScanRequest)
		code   string
		detail string
	}{
		"scanning off on the host": {
			mod:  func(c *Config) { c.On = false; rematchPin(c) },
			code: scanwire.ErrDisabledByHost, detail: "turned off",
		},
		"a request that is not valid": {
			mod:  rematchPin,
			req:  func(q *scanwire.ScanRequest) { q.Platform = "Linux" },
			code: scanwire.ErrInvalidRequest, detail: "platform",
		},
		"a scanner that cannot re-match": {
			code: scanwire.ErrInvalidRequest, detail: "cannot re-match",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := newServeRig(t, 0, tc.mod)
			a, b := net.Pipe()
			agentSide, err := yamux.Server(a, yamux.DefaultConfig())
			if err != nil {
				t.Fatalf("yamux server: %v", err)
			}
			serverSide, err := yamux.Client(b, yamux.DefaultConfig())
			if err != nil {
				t.Fatalf("yamux client: %v", err)
			}
			t.Cleanup(func() { _ = serverSide.Close(); _ = agentSide.Close() })
			served := make(chan struct{})
			go func() {
				defer close(served)
				st, err := agentSide.AcceptStream()
				if err != nil {
					return
				}
				r.svc.Serve(t.Context(), st)
			}()
			st, err := serverSide.OpenStream()
			if err != nil {
				t.Fatalf("open the stream: %v", err)
			}
			// What RunScan does: the request, the whole inventory, then the read.
			type outcome struct {
				res scanwire.ScanResult
				err error
			}
			done := make(chan outcome, 1)
			go func() {
				req := rematchRequest("rm-1", inv, tc.req)
				if err := scanwire.WriteFrame(st, req); err != nil {
					done <- outcome{err: err}
					return
				}
				seq := 0
				for rest := inv; len(rest) > 0; seq++ {
					n := min(len(rest), scanwire.MaxInventoryChunkToAgent)
					if err := scanwire.WriteFrame(st, scanwire.ScanInventoryChunk{T: scanwire.TypeScanInventoryChunk, JobID: "rm-1", Seq: seq, Data: rest[:n]}); err != nil {
						done <- outcome{err: err}
						return
					}
					rest = rest[n:]
				}
				sum := sha256.Sum256(inv)
				if err := scanwire.WriteFrame(st, scanwire.ScanInventoryEnd{T: scanwire.TypeScanInventoryEnd, JobID: "rm-1", Size: int64(len(inv)), SHA256: hex.EncodeToString(sum[:])}); err != nil {
					done <- outcome{err: err}
					return
				}
				body, err := scanwire.ReadFrame(st, scanwire.MaxResultFrameBytes)
				if err != nil {
					done <- outcome{err: err}
					return
				}
				var res scanwire.ScanResult
				err = json.Unmarshal(body, &res)
				done <- outcome{res: res, err: err}
			}()
			got := testsupport.Await(t, "the refusal to reach the server", done)
			if got.err != nil {
				t.Fatalf("the server's write or read failed: %v", got.err)
			}
			if got.res.Error != tc.code || !strings.Contains(got.res.Detail, tc.detail) {
				t.Errorf("result = %+v, want %s with %q in its detail", got.res, tc.code, tc.detail)
			}
			_ = st.Close()
			testsupport.Await(t, "Serve to return", served)
		})
	}
}

// A finished rematch entry does not keep its input: it stays reachable through its
// listeners until the last stream detaches, and the input is up to 8 MiB (IN-03).
func TestRematchEntryDropsItsInputWhenItEnds(t *testing.T) {
	inv := gzipOf(t, scantest.FixtureInventory())
	r := newServeRig(t, 0, rematchPin)
	run := &rematchRun{}
	r.eng.script = r.eng.rematchWrapper(run)
	req := rematchRequest("rm-1", inv, nil)
	l, e, _, res := r.svc.admitRematch(t.Context(), req, inv)
	if res != nil {
		t.Fatalf("admitRematch refused: %+v", res)
	}
	defer r.svc.detach(e, l)
	testsupport.Await(t, "the rematch to finish", e.done)
	r.svc.mu.Lock()
	held := e.invIn
	r.svc.mu.Unlock()
	if held != nil {
		t.Errorf("a finished entry holds %d bytes of input, want none", len(held))
	}
	if e.result.Report == nil {
		t.Errorf("result = %+v, want the report", e.result)
	}
	if run.count() != 1 {
		t.Errorf("the wrapper ran %d times, want 1", run.count())
	}
}
