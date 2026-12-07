// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package tunnel_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/internal/tunnel/tunneltest"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
)

// The inventory crosses the tunnel after a result (D-08) and before a rematch
// (D-08a): chunk frames and one end frame, both ways, verified on read.

// inventoryBytes is n deterministic bytes standing in for a gzip inventory: the
// server never opens it, so the content only has to be recognisable.
func inventoryBytes(n int) []byte {
	b := make([]byte, n)
	x := uint32(2463534242)
	for i := range b {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		b[i] = byte(x & 0xff)
	}
	return b
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// scanCall is an ordinary scan of nginx under jobID.
func scanCall(jobID string) tunnel.ScanCall {
	return tunnel.ScanCall{Request: scanwire.ScanRequest{JobID: jobID, Image: "nginx:1.27", Platform: "linux/amd64"}}
}

// inventoryFrames is the chunk frames and the end frame of inv for jobID, in chunks
// of at most chunk bytes.
func inventoryFrames(jobID string, inv []byte, chunk int) []any {
	var out []any
	for seq, off := 0, 0; off < len(inv); seq++ {
		n := min(chunk, len(inv)-off)
		out = append(out, scanwire.ScanInventoryChunk{T: scanwire.TypeScanInventoryChunk, JobID: jobID, Seq: seq, Data: inv[off : off+n]})
		off += n
	}
	return append(out, scanwire.ScanInventoryEnd{T: scanwire.TypeScanInventoryEnd, JobID: jobID, Size: int64(len(inv)), SHA256: sha256Hex(inv)})
}

// inventoryResult is a result frame that announces size inventory bytes.
func inventoryResult(jobID string, size int64) scanwire.ScanResult {
	return scanwire.ScanResult{T: scanwire.TypeScanResult, JobID: jobID, Report: goodReport(), InventorySize: size}
}

func TestRunScanInventory(t *testing.T) {
	inv := inventoryBytes(3 << 20)
	srv, _, sess := scanAgentWith(t, nil, scanFacts(), func(req scanwire.ScanRequest) []any {
		return append([]any{
			scanwire.ScanAccepted{T: scanwire.TypeScanAccepted, JobID: req.JobID},
			inventoryResult(req.JobID, int64(len(inv))),
		}, inventoryFrames(req.JobID, inv, 768<<10)...)
	}, nil)
	agentID := sess.AgentID

	out, err := srv.Hub.RunScan(testsupport.Context(t), agentID, scanCall("job-inv"))
	if err != nil {
		t.Fatal(err)
	}
	if out.InventoryErr != nil {
		t.Fatalf("InventoryErr = %v, want nil", out.InventoryErr)
	}
	if out.Result.Report == nil || out.Result.JobID != "job-inv" {
		t.Fatalf("result = %+v, want the report of job-inv", out.Result)
	}
	if !bytes.Equal(out.Inventory, inv) {
		t.Errorf("the inventory differs: got %d bytes, want %d", len(out.Inventory), len(inv))
	}
	if want := sha256Hex(inv); out.InventorySHA256 != want {
		t.Errorf("InventorySHA256 = %q, want %q", out.InventorySHA256, want)
	}

	// Hub.Scan on the same exchange gives the same result and drops the inventory.
	res, err := srv.Hub.Scan(testsupport.Context(t), agentID, scanCall("job-inv").Request, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Report == nil || res.JobID != "job-inv" || res.InventorySize != int64(len(inv)) {
		t.Errorf("Hub.Scan result = %+v, want the same result RunScan returned", res)
	}
}

func TestRunScanInventoryNone(t *testing.T) {
	srv, _, sess := scanAgentWith(t, nil, scanFacts(), func(req scanwire.ScanRequest) []any {
		return []any{inventoryResult(req.JobID, 0)}
	}, nil)

	out, err := srv.Hub.RunScan(testsupport.Context(t), sess.AgentID, scanCall("job-none"))
	if err != nil {
		t.Fatal(err)
	}
	if out.Result.Report == nil || out.Inventory != nil || out.InventorySHA256 != "" || out.InventoryErr != nil {
		t.Errorf("outcome = %+v, want the report and no inventory and no error", out)
	}
}

// rematchCall is a valid rematch of inv under jobID.
func rematchCall(jobID string, inv []byte) tunnel.ScanCall {
	return tunnel.ScanCall{
		Request:   scanwire.ScanRequest{JobID: jobID, Mode: scanwire.ModeRematch, ConfigDigest: "sha256:" + hex64("a"), Platform: "linux/amd64"},
		Inventory: inv,
	}
}

// rematchSeen is what a fake agent received on a rematch: the request and the inventory.
type rematchSeen struct {
	req scanwire.ScanRequest
	inv []byte
}

// scanPeerAgent enrols an agent with the given scan facts whose scan streams are
// served by AnswerScanWith.
func scanPeerAgent(t *testing.T, facts *wire.ScanFacts, p tunneltest.ScanPeer) (*tunneltest.Server, *tunneltest.Conn, *tunnel.Session) {
	t.Helper()
	srv := timed(t, nil)
	env := srv.NewEnvironment(t, "Production")
	c := srv.Dial(t, tunneltest.Agent{Token: env.Token, Scan: facts})
	if c.Welcome == nil {
		t.Fatalf("enrol was refused: %+v", c.Refuse)
	}
	c.AnswerScanWith(t, p)
	s, err := srv.Hub.AwaitSession(testsupport.Context(t), c.Identity.AgentID, func(s *tunnel.Session) bool { return s != nil })
	if err != nil {
		t.Fatal(err)
	}
	return srv, c, s
}

func TestRunScanRematchRequest(t *testing.T) {
	inv := inventoryBytes(scanwire.MaxInventoryBytes)
	seen := make(chan rematchSeen, 1)
	srv, c, sess := scanPeerAgent(t, scanFacts(), tunneltest.ScanPeer{OnRequest: func(req scanwire.ScanRequest, got []byte) []any {
		seen <- rematchSeen{req, got}
		return []any{scanwire.ScanResult{T: scanwire.TypeScanResult, JobID: req.JobID, Report: goodReport()}}
	}})

	out, err := srv.Hub.RunScan(testsupport.Context(t), sess.AgentID, rematchCall("job-rm", inv))
	if err != nil {
		t.Fatal(err)
	}
	if out.Result.Report == nil || out.InventoryErr != nil || out.Inventory != nil {
		t.Fatalf("outcome = %+v, want the report and no inventory", out)
	}
	got := <-seen
	if !bytes.Equal(got.inv, inv) {
		t.Errorf("the agent received %d inventory bytes that differ from the %d sent", len(got.inv), len(inv))
	}
	if r := got.req; r.Mode != scanwire.ModeRematch || r.Image != "" || r.InventorySize != int64(len(inv)) || r.ConfigDigest != "sha256:"+hex64("a") || r.Platform != "linux/amd64" {
		t.Errorf("request = %+v, want a rematch with no image announcing %d bytes", r, len(inv))
	}
	// 8 MiB in chunks of 32 KiB. The agent end checks each frame is under
	// MaxRequestFrameBytes, that Seq ascends from 0, and the size and SHA-256.
	if want := int32(scanwire.MaxInventoryBytes / scanwire.MaxInventoryChunkToAgent); c.ScanInventoryChunks.Load() != want {
		t.Errorf("the agent received %d chunks, want %d", c.ScanInventoryChunks.Load(), want)
	}
}

func TestRunScanRefusesBadRematch(t *testing.T) {
	srv, c, sess := scanAgentWith(t, nil, scanFacts(), func(req scanwire.ScanRequest) []any {
		return []any{scanwire.ScanResult{T: scanwire.TypeScanResult, JobID: req.JobID, Report: goodReport()}}
	}, nil)
	ok := inventoryBytes(100)
	mod := func(f func(*tunnel.ScanCall)) tunnel.ScanCall {
		c := rematchCall("job-bad", ok)
		f(&c)
		return c
	}
	cases := []struct {
		name string
		call tunnel.ScanCall
	}{
		{"an image is set", mod(func(c *tunnel.ScanCall) { c.Request.Image = "nginx:1.27" })},
		{"no config digest", mod(func(c *tunnel.ScanCall) { c.Request.ConfigDigest = "" })},
		{"no sha256 prefix", mod(func(c *tunnel.ScanCall) { c.Request.ConfigDigest = hex64("a") })},
		{"upper-case digest", mod(func(c *tunnel.ScanCall) { c.Request.ConfigDigest = "sha256:" + hex64("A") })},
		{"short digest", mod(func(c *tunnel.ScanCall) { c.Request.ConfigDigest = "sha256:" + hex64("a")[1:] })},
		{"non-hex digest", mod(func(c *tunnel.ScanCall) { c.Request.ConfigDigest = "sha256:" + hex64("g") })},
		{"no platform", mod(func(c *tunnel.ScanCall) { c.Request.Platform = "" })},
		{"platform too long", mod(func(c *tunnel.ScanCall) { c.Request.Platform = strings.Repeat("p", scanwire.MaxPlatformLen+1) })},
		{"zero inventory bytes", mod(func(c *tunnel.ScanCall) { c.Inventory = nil })},
		{"inventory over the cap", mod(func(c *tunnel.ScanCall) { c.Inventory = make([]byte, scanwire.MaxInventoryBytes+1) })},
		{"unknown mode", mod(func(c *tunnel.ScanCall) { c.Request.Mode = "replay" })},
		{"an ordinary scan with an inventory", tunnel.ScanCall{Request: scanwire.ScanRequest{JobID: "job-bad", Image: "nginx:1.27"}, Inventory: ok}},
		{"an ordinary scan with a config digest", tunnel.ScanCall{Request: scanwire.ScanRequest{JobID: "job-bad", Image: "nginx:1.27", ConfigDigest: "sha256:" + hex64("a")}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := srv.Hub.RunScan(testsupport.Context(t), sess.AgentID, tc.call)
			if !errors.Is(err, tunnel.ErrInvalidScanRequest) {
				t.Errorf("err = %v, want ErrInvalidScanRequest", err)
			}
		})
	}
	// No stream was opened for any of them: the next valid scan is the first.
	if _, err := srv.Hub.RunScan(testsupport.Context(t), sess.AgentID, rematchCall("job-ok", ok)); err != nil {
		t.Fatal(err)
	}
	if n := c.ScanStreams.Load(); n != 1 {
		t.Errorf("the agent saw %d scan streams, want only the valid one", n)
	}
}

// An agent whose scan facts are below the rematch version is never sent a rematch,
// by whoever calls (D-08, WR-03): nothing is opened and the error says it needs an
// update. An ordinary scan of the same agent still runs.
func TestRunScanRefusesARematchForAnAgentBelowTheRematchVersion(t *testing.T) {
	facts := scanFacts()
	facts.V = wire.ScanProtoRematch - 1
	srv, c, sess := scanAgentWith(t, nil, facts, func(req scanwire.ScanRequest) []any {
		return []any{scanwire.ScanResult{T: scanwire.TypeScanResult, JobID: req.JobID, Report: goodReport()}}
	}, nil)
	ctx := testsupport.Context(t)
	if _, err := srv.Hub.RunScan(ctx, sess.AgentID, rematchCall("job-old", inventoryBytes(100))); !errors.Is(err, tunnel.ErrScanUnsupported) {
		t.Fatalf("RunScan = %v, want ErrScanUnsupported", err)
	}
	if n := c.ScanStreams.Load(); n != 0 {
		t.Fatalf("the agent saw %d scan streams, want none", n)
	}
	if _, err := srv.Hub.RunScan(ctx, sess.AgentID, scanCall("job-plain")); err != nil {
		t.Fatalf("an ordinary scan of the same agent: %v", err)
	}
}

func TestRunScanInventoryViolations(t *testing.T) {
	inv := inventoryBytes(100 << 10)
	const job = "job-v"
	chunk := func(job string, seq int, data []byte) scanwire.ScanInventoryChunk {
		return scanwire.ScanInventoryChunk{T: scanwire.TypeScanInventoryChunk, JobID: job, Seq: seq, Data: data}
	}
	end := func(job string, size int64, sum string) scanwire.ScanInventoryEnd {
		return scanwire.ScanInventoryEnd{T: scanwire.TypeScanInventoryEnd, JobID: job, Size: size, SHA256: sum}
	}
	size := int64(len(inv))
	good := sha256Hex(inv)
	big := inventoryBytes(scanwire.MaxInventoryChunkFromAgent + 1)
	cases := []struct {
		name     string
		announce int64
		frames   []any
	}{
		{"a Seq gap", size, []any{chunk(job, 0, inv[:50<<10]), chunk(job, 2, inv[50<<10:]), end(job, size, good)}},
		{"a Seq that starts at 1", size, []any{chunk(job, 1, inv), end(job, size, good)}},
		{"a repeated Seq", size, []any{chunk(job, 0, inv[:50<<10]), chunk(job, 0, inv[50<<10:]), end(job, size, good)}},
		{"a chunk for another job", size, []any{chunk("other", 0, inv), end(job, size, good)}},
		{"an end frame for another job", size, []any{chunk(job, 0, inv), end("other", size, good)}},
		{"a chunk over MaxInventoryChunkFromAgent", int64(len(big)), []any{chunk(job, 0, big), end(job, int64(len(big)), sha256Hex(big))}},
		{"an empty chunk", size, []any{chunk(job, 0, nil), chunk(job, 1, inv), end(job, size, good)}},
		{"a total over the announced size", size - 1, []any{chunk(job, 0, inv), end(job, size-1, good)}},
		{"an end frame before the announced size", size + 1, []any{chunk(job, 0, inv), end(job, size+1, good)}},
		{"an end frame with another size", size, []any{chunk(job, 0, inv), end(job, size-1, good)}},
		{"a SHA-256 that does not match", size, []any{chunk(job, 0, inv), end(job, size, sha256Hex([]byte("other")))}},
		{"an upper-case SHA-256", size, []any{chunk(job, 0, inv), end(job, size, strings.ToUpper(good))}},
		{"an announced size over MaxInventoryBytes", scanwire.MaxInventoryBytes + 1, []any{chunk(job, 0, inv), end(job, size, good)}},
		{"a negative announced size", -1, []any{chunk(job, 0, inv), end(job, size, good)}},
		{"a frame of another type", size, []any{scanwire.ScanAccepted{T: scanwire.TypeScanAccepted, JobID: job}, chunk(job, 0, inv), end(job, size, good)}},
		{"one-byte chunks that add up to the announced size", 3, []any{chunk(job, 0, inv[:1]), chunk(job, 1, inv[1:2]), chunk(job, 2, inv[2:3]), end(job, 3, sha256Hex(inv[:3]))}},
		{"a chunk just under the floor that does not end the inventory", size, []any{chunk(job, 0, inv[:tunnel.InventoryMinChunk-1]), chunk(job, 1, inv[tunnel.InventoryMinChunk-1:]), end(job, size, good)}},
		{"a stream that ends with no end frame", size, []any{chunk(job, 0, inv)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, sess := scanAgentWith(t, nil, scanFacts(), func(req scanwire.ScanRequest) []any {
				return append([]any{inventoryResult(req.JobID, tc.announce)}, tc.frames...)
			}, nil)
			out, err := srv.Hub.RunScan(testsupport.Context(t), sess.AgentID, scanCall(job))
			if err != nil {
				t.Fatalf("err = %v, want the result with InventoryErr set", err)
			}
			if out.Result.Report == nil {
				t.Errorf("result = %+v, want the report kept", out.Result)
			}
			if !errors.Is(out.InventoryErr, tunnel.ErrInventory) {
				t.Errorf("InventoryErr = %v, want ErrInventory", out.InventoryErr)
			}
			if out.Inventory != nil || out.InventorySHA256 != "" {
				t.Errorf("an inventory of %d bytes was returned beside an error", len(out.Inventory))
			}
		})
	}
}

// A small last chunk is how an inventory ends, so the floor does not apply to it,
// and a chunk exactly at the floor passes.
func TestRunScanInventoryTakesASmallLastChunk(t *testing.T) {
	inv := inventoryBytes(tunnel.InventoryMinChunk + 1)
	srv, _, sess := scanAgentWith(t, nil, scanFacts(), func(req scanwire.ScanRequest) []any {
		return append([]any{inventoryResult(req.JobID, int64(len(inv)))}, inventoryFrames(req.JobID, inv, tunnel.InventoryMinChunk)...)
	}, nil)
	out, err := srv.Hub.RunScan(testsupport.Context(t), sess.AgentID, scanCall("job-last"))
	if err != nil || out.InventoryErr != nil || !bytes.Equal(out.Inventory, inv) {
		t.Fatalf("err = %v, InventoryErr = %v, got %d bytes, want the %d sent", err, out.InventoryErr, len(out.Inventory), len(inv))
	}
}

// The whole inventory read has a time bound that grows with its size and stops at a
// cap, so a stream of frames each inside the idle gap cannot hold a scan slot
// without end (WR-04).
func TestInventoryBudget(t *testing.T) {
	gap := time.Minute
	if got := tunnel.InventoryBudget(1, gap); got != gap {
		t.Errorf("budget of one byte = %v, want one idle gap", got)
	}
	if got, want := tunnel.InventoryBudget(scanwire.MaxInventoryBytes, gap), gap+128*time.Second; got != want {
		t.Errorf("budget of the largest inventory = %v, want %v", got, want)
	}
	if got := tunnel.InventoryBudget(1<<40, gap); got != 5*time.Minute {
		t.Errorf("budget of a huge size = %v, want the 5 minute cap", got)
	}
	if got := tunnel.InventoryBudget(1<<40, 10*time.Minute); got != 10*time.Minute {
		t.Errorf("budget under a gap over the cap = %v, want the gap", got)
	}
}

// TestRunScanInventoryAtTheCaps reads the largest inventory an agent may send, in
// chunks of the largest size, and a chunk exactly at the cap.
func TestRunScanInventoryAtTheCaps(t *testing.T) {
	inv := inventoryBytes(scanwire.MaxInventoryBytes)
	srv, _, sess := scanAgentWith(t, nil, scanFacts(), func(req scanwire.ScanRequest) []any {
		return append([]any{inventoryResult(req.JobID, int64(len(inv)))}, inventoryFrames(req.JobID, inv, scanwire.MaxInventoryChunkFromAgent)...)
	}, nil)
	out, err := srv.Hub.RunScan(testsupport.Context(t), sess.AgentID, scanCall("job-max"))
	if err != nil || out.InventoryErr != nil {
		t.Fatalf("err = %v, InventoryErr = %v, want both nil", err, out.InventoryErr)
	}
	if !bytes.Equal(out.Inventory, inv) {
		t.Errorf("got %d inventory bytes, want the %d sent", len(out.Inventory), len(inv))
	}
}

func TestMaxScanStreamFitsMaxInventory(t *testing.T) {
	// A result frame at its cap, then the largest inventory in chunks of 1 MiB: each
	// frame is 4 bytes of length and the JSON, whose data is base64.
	chunks := scanwire.MaxInventoryBytes / scanwire.MaxInventoryChunkFromAgent
	chunkFrame := 4 + (scanwire.MaxInventoryChunkFromAgent+2)/3*4 + 256 // 256 for the other fields
	need := 4 + scanwire.MaxResultFrameBytes + chunks*chunkFrame + 4 + 256
	if tunnel.MaxScanStreamBytes < need {
		t.Errorf("MaxScanStreamBytes = %d, but a maximal result and inventory need %d", tunnel.MaxScanStreamBytes, need)
	}
	if over := tunnel.MaxScanStreamBytes - need; over < 1<<20 {
		t.Errorf("MaxScanStreamBytes leaves %d bytes for progress frames, want at least 1 MiB", over)
	}
}
