// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package tunnel_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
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
		b[i] = byte(x)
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
