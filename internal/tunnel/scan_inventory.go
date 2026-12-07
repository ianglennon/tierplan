// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package tunnel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/wire"
)

// ErrInventory means the inventory an agent sent after a scan result is not valid:
// a frame out of order, for another job, over a cap, or a size or SHA-256 that does
// not match. It rides in ScanOutcome.InventoryErr; the result itself stays good.
var ErrInventory = errors.New("the agent sent an inventory that is not valid")

// maxInventoryFrameBytes is the largest frame of an inventory the server reads from
// an agent: a chunk of scanwire.MaxInventoryChunkFromAgent raw bytes as base64 in
// JSON, with room for the other fields.
const maxInventoryFrameBytes = (scanwire.MaxInventoryChunkFromAgent+2)/3*4 + 1<<10

// inventoryMinChunk is the smallest chunk the server accepts from an agent unless it
// completes the inventory. An agent sends chunks of MaxInventoryChunkFromAgent, so
// the floor costs a real agent nothing; it stops an agent that sends one byte per
// frame to keep a scan slot open (WR-04).
const inventoryMinChunk = 16 << 10

// inventoryMinRate is the slowest rate, in bytes a second, at which the server waits
// for an inventory; inventoryMaxTime caps the wait whatever the size.
const (
	inventoryMinRate = 64 << 10
	inventoryMaxTime = 5 * time.Minute
)

// inventoryBudget is the most time readInventory spends on an inventory of size
// bytes in all: one idle gap, plus the time size bytes take at inventoryMinRate,
// never over inventoryMaxTime. The idle gap alone renews per frame, so it does not
// bound the whole read (WR-04).
func inventoryBudget(size int64, gap time.Duration) time.Duration {
	return min(gap+time.Duration(size/inventoryMinRate)*time.Second, max(inventoryMaxTime, gap))
}

// ScanCall is one call to RunScan.
type ScanCall struct {
	// Request is the scan to run.
	Request scanwire.ScanRequest
	// Inventory is the gzip inventory a rematch sends: 1 to scanwire.MaxInventoryBytes
	// bytes, which RunScan cuts into chunks of at most
	// scanwire.MaxInventoryChunkToAgent after the request. It is empty for an
	// ordinary scan and required for a rematch.
	Inventory []byte
	// Progress, when not nil, is called for each valid progress frame.
	Progress func(scanwire.ScanProgress)
}

// ScanOutcome is what RunScan returns once the agent has answered.
type ScanOutcome struct {
	// Result is the agent's answer, checked by validateResult.
	Result scanwire.ScanResult
	// Inventory is the gzip bytes the agent sent after the result, exactly as it sent
	// them: the server never decompresses them. Nil when the result announced none
	// or the inventory was not valid.
	Inventory []byte
	// InventorySHA256 is the lower-case hex SHA-256 of Inventory, which the agent's
	// end frame matched. Empty when Inventory is nil.
	InventorySHA256 string
	// InventoryErr is non-nil, wrapping ErrInventory, when the agent announced an
	// inventory the server could not read whole and verified. The caller ingests
	// the Result without an inventory.
	InventoryErr error
}

// RunScan is Scan that also returns the inventory the agent sends after its result
// (D-08) and sends a rematch inventory after its request (D-08a). It asks only an
// agent that reported scan facts in its handshake. The outcome's Result is set
// whenever the error is nil, whatever became of the inventory. An invalid call is
// ErrInvalidScanRequest and nothing is sent.
func (s *Session) RunScan(ctx context.Context, call ScanCall) (ScanOutcome, error) {
	var zero ScanOutcome
	if s == nil {
		return zero, fmt.Errorf("%w: no session", ErrAgentGone)
	}
	if s.Facts.Scan == nil {
		return zero, fmt.Errorf("agent %s: %w", s.AgentID, ErrScanUnsupported)
	}
	req := call.Request
	if err := validateScanRequest(req); err != nil {
		return zero, err
	}
	// An agent below the rematch version is never sent a rematch (D-08): this is
	// the one place every caller passes, so it is enforced here, not only by the
	// planner (WR-03).
	if req.Mode == scanwire.ModeRematch && s.Facts.Scan.V < wire.ScanProtoRematch {
		return zero, fmt.Errorf("agent %s: %w: it does not speak rematch (scan facts v%d)", s.AgentID, ErrScanUnsupported, s.Facts.Scan.V)
	}
	switch n := len(call.Inventory); {
	case req.Mode == scanwire.ModeRematch && (n < 1 || n > scanwire.MaxInventoryBytes):
		return zero, fmt.Errorf("%w: a rematch inventory must be 1 to %d bytes, not %d", ErrInvalidScanRequest, scanwire.MaxInventoryBytes, n)
	case req.Mode != scanwire.ModeRematch && n > 0:
		return zero, fmt.Errorf("%w: only a rematch sends an inventory", ErrInvalidScanRequest)
	}
	// The size announced is the one sent, whatever the caller put in the request.
	req.InventorySize = int64(len(call.Inventory))
	req.T = scanwire.TypeScanRequest
	req.V = scanwire.ProtoVersion
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	st, release, err := s.openScan(ctx, false)
	if err != nil {
		return zero, err
	}
	defer release()

	// The request is written under the idle gap, as ScanOff writes under its own
	// deadline, so an agent that stops reading cannot hold the write (IN-03). The
	// deadline just set may have overwritten the one a cancel put in the past, so
	// the context is looked at after it is set.
	_ = st.SetWriteDeadline(time.Now().Add(s.scanGap()))
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if _, err := st.Write([]byte{wire.StreamKindScan}); err != nil {
		return zero, StreamTransport{s: s}.wrap(err)
	}
	if err := scanwire.WriteFrame(st, req); err != nil {
		return zero, StreamTransport{s: s}.wrap(err)
	}
	if err := s.writeInventory(ctx, st, req.JobID, call.Inventory); err != nil {
		return zero, err
	}
	lr := io.LimitReader(st, MaxScanStreamBytes)
	for {
		_ = st.SetReadDeadline(time.Now().Add(s.scanGap()))
		// The deadline just set may have overwritten the one a cancel put in the
		// past, so the context is looked at after it is set, not before.
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		body, err := scanwire.ReadFrame(lr, scanwire.MaxResultFrameBytes)
		if err != nil {
			return zero, s.scanReadError(ctx, err)
		}
		typ, err := scanwire.Peek(body)
		if err != nil {
			return zero, fmt.Errorf("agent %s sent a scan frame that is not valid: %w", s.AgentID, err)
		}
		switch typ {
		case scanwire.TypeScanAccepted:
			var f scanwire.ScanAccepted
			if err := s.decodeScanFrame(body, &f); err != nil {
				return zero, err
			}
			if err := s.checkJob(req.JobID, f.JobID); err != nil {
				return zero, err
			}
			if call.Progress != nil {
				// A negative position from the agent is no position.
				call.Progress(scanwire.ScanProgress{T: scanwire.TypeScanProgress, JobID: f.JobID, State: scanwire.StateQueued, QueuePosition: max(f.QueuePosition, 0)})
			}
		case scanwire.TypeScanProgress:
			var f scanwire.ScanProgress
			if err := s.decodeScanFrame(body, &f); err != nil {
				return zero, err
			}
			if err := s.checkJob(req.JobID, f.JobID); err != nil {
				return zero, err
			}
			// Progress is advisory: a state the server does not know is no news, and a
			// negative count from the agent reads as zero.
			if call.Progress != nil && validProgressState(f.State) {
				f.Bytes, f.QueuePosition = max(f.Bytes, 0), max(f.QueuePosition, 0)
				call.Progress(f)
			}
		case scanwire.TypeScanResult:
			var f scanwire.ScanResult
			if err := s.decodeScanFrame(body, &f); err != nil {
				return zero, err
			}
			if err := s.checkJob(req.JobID, f.JobID); err != nil {
				return zero, err
			}
			validateResult(&f)
			out := ScanOutcome{Result: f}
			if f.InventorySize == 0 {
				return out, nil
			}
			inv, sum, err := s.readInventory(ctx, st, lr, req.JobID, f.InventorySize)
			if err != nil {
				if cerr := ctx.Err(); cerr != nil {
					return zero, cerr
				}
				out.InventoryErr = err
				return out, nil
			}
			out.Inventory, out.InventorySHA256 = inv, sum
			return out, nil
		default:
			// A frame type this server does not know is ignored, so a later agent can
			// add one.
		}
	}
}

// writeInventory sends inv, the gzip bytes of a rematch, as ScanInventoryChunk
// frames of at most scanwire.MaxInventoryChunkToAgent raw bytes, Seq from 0, then one
// ScanInventoryEnd with the total size and SHA-256 (D-08a). Each frame is written
// under a fresh deadline of the idle gap, so an agent that stops reading cannot hold
// the write, and the context is looked at after the deadline is set, as the
// request write does. It sends nothing for an empty inv.
func (s *Session) writeInventory(ctx context.Context, st *yamux.Stream, jobID string, inv []byte) error {
	if len(inv) == 0 {
		return nil
	}
	send := func(frame any) error {
		_ = st.SetWriteDeadline(time.Now().Add(s.scanGap()))
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := scanwire.WriteFrame(st, frame); err != nil {
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			return StreamTransport{s: s}.wrap(err)
		}
		return nil
	}
	for seq, off := 0, 0; off < len(inv); seq++ {
		n := min(scanwire.MaxInventoryChunkToAgent, len(inv)-off)
		if err := send(scanwire.ScanInventoryChunk{T: scanwire.TypeScanInventoryChunk, JobID: jobID, Seq: seq, Data: inv[off : off+n]}); err != nil {
			return err
		}
		off += n
	}
	sum := sha256.Sum256(inv)
	return send(scanwire.ScanInventoryEnd{T: scanwire.TypeScanInventoryEnd, JobID: jobID, Size: int64(len(inv)), SHA256: hex.EncodeToString(sum[:])})
}

// minTime is the earlier of a and b.
func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// readInventory reads the chunk frames and the end frame an agent sends after a
// result that announced size gzip bytes (D-08, D-07), from lr, under the idle gap of
// the session for each frame and inventoryBudget for the whole. It returns the bytes and their SHA-256 only when every
// check passed: the job ID of each frame, Seq from 0 rising by one, a chunk of at
// most MaxInventoryChunkFromAgent bytes (the frame cap does not enforce that), a
// running total never over size, and an end frame whose Size and SHA256 match the
// bytes read and size. Nothing is decompressed. Any other frame is a violation, and
// so is a read that fails: the error wraps ErrInventory, or is the context's error
// when it was cancelled.
func (s *Session) readInventory(ctx context.Context, st *yamux.Stream, lr io.Reader, jobID string, size int64) ([]byte, string, error) {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("agent %s: %w: %s", s.AgentID, ErrInventory, fmt.Sprintf(format, a...))
	}
	if size < 0 || size > scanwire.MaxInventoryBytes {
		return nil, "", bad("it announced %d bytes, more than the %d the server takes", size, scanwire.MaxInventoryBytes)
	}
	var (
		inv      = make([]byte, 0, min(size, scanwire.MaxInventoryChunkFromAgent))
		next     int
		sum      = sha256.New()
		deadline = time.Now().Add(inventoryBudget(size, s.scanGap()))
	)
	for {
		// Each frame waits one idle gap, but the whole read ends at the deadline.
		_ = st.SetReadDeadline(minTime(time.Now().Add(s.scanGap()), deadline))
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		body, err := scanwire.ReadFrame(lr, maxInventoryFrameBytes)
		if err != nil {
			if cerr := ctx.Err(); cerr != nil {
				return nil, "", cerr
			}
			return nil, "", bad("the stream ended, ran out of time or had a frame over its cap after %d of %d bytes: %v", len(inv), size, err)
		}
		typ, err := scanwire.Peek(body)
		if err != nil {
			return nil, "", bad("a frame is not valid: %v", err)
		}
		switch typ {
		case scanwire.TypeScanInventoryChunk:
			var ck scanwire.ScanInventoryChunk
			if err := s.decodeScanFrame(body, &ck); err != nil {
				return nil, "", bad("a chunk is not valid: %v", err)
			}
			switch {
			case ck.JobID != jobID:
				return nil, "", bad("a chunk is for another job")
			case ck.Seq != next:
				return nil, "", bad("chunk %d came where chunk %d belongs", ck.Seq, next)
			case len(ck.Data) == 0:
				return nil, "", bad("chunk %d is empty", ck.Seq)
			case len(ck.Data) > scanwire.MaxInventoryChunkFromAgent:
				return nil, "", bad("chunk %d is %d bytes, over the %d cap", ck.Seq, len(ck.Data), scanwire.MaxInventoryChunkFromAgent)
			case int64(len(inv)+len(ck.Data)) > size:
				return nil, "", bad("the chunks run past the announced %d bytes", size)
			case len(ck.Data) < inventoryMinChunk && int64(len(inv)+len(ck.Data)) < size:
				return nil, "", bad("chunk %d is %d bytes, under the %d a chunk that does not end the inventory has", ck.Seq, len(ck.Data), inventoryMinChunk)
			}
			inv = append(inv, ck.Data...)
			sum.Write(ck.Data)
			next++
		case scanwire.TypeScanInventoryEnd:
			var end scanwire.ScanInventoryEnd
			if err := s.decodeScanFrame(body, &end); err != nil {
				return nil, "", bad("the end frame is not valid: %v", err)
			}
			got := hex.EncodeToString(sum.Sum(nil))
			switch {
			case end.JobID != jobID:
				return nil, "", bad("the end frame is for another job")
			case int64(len(inv)) != size:
				return nil, "", bad("the end frame came after %d of the announced %d bytes", len(inv), size)
			case end.Size != size:
				return nil, "", bad("the end frame says %d bytes, the result said %d", end.Size, size)
			case end.SHA256 != got:
				return nil, "", bad("the SHA-256 in the end frame does not match the bytes read")
			}
			return inv, got, nil
		default:
			return nil, "", bad("an unexpected %q frame", typ)
		}
	}
}

// RunScan runs Session.RunScan on the live session of agentID. ErrAgentGone when
// the agent has none. When the result says the agent has no DB it can scan with,
// the hub offers it one under the eligibility of a hello (D-12). Callers: the scan
// service (plan 32-14) and, through Hub.Scan, the callers of earlier phases.
func (h *Hub) RunScan(ctx context.Context, agentID string, call ScanCall) (ScanOutcome, error) {
	s := h.Session(agentID)
	if s == nil {
		return ScanOutcome{}, fmt.Errorf("agent %s: %w", agentID, ErrAgentGone)
	}
	out, err := s.RunScan(ctx, call)
	if err == nil && out.Result.Error == scanwire.ErrDBMissing {
		// The agent has no DB it can scan with (a volume that was lost, a first scan before
		// the first sync): offer it one now, under the eligibility of a hello (D-12). The
		// result is the agent's own word that it holds no usable DB, so the view seeded at
		// hello or left by an earlier install is wrong now: reset it, or the build it names
		// reads as current and nothing is offered.
		s.setDB(func(v *dbView) { v.DB, v.BuiltAt = wire.ScanDBAbsent, time.Time{} })
		h.offerDB(s)
	}
	return out, err
}
