// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"regexp"
	"sync/atomic"
	"time"

	"github.com/distribution/reference"

	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/wire"
)

const (
	// readRequestTimeout bounds the wait for a stream's one request frame.
	readRequestTimeout = 10 * time.Second
	// writeTimeout is renewed before every chunk written, so a server that stopped
	// reading cannot hold a stream forever, and a big report is not cut by a
	// deadline meant for a small frame (yamux's own write timeout is 10 s).
	writeTimeout = 10 * time.Second
	// writeChunk is the most one Write on the stream carries.
	writeChunk = 256 << 10
	// engineCallTimeout bounds the engine calls made to admit a request.
	engineCallTimeout = 30 * time.Second
)

var (
	jobIDPattern    = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	imageIDPattern  = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	platformPattern = regexp.MustCompile(`^[a-z0-9]+/[a-z0-9]+(/[a-z0-9]+)?$`)
)

// chunkedWriter writes to a stream in writeChunk pieces and renews the write
// deadline before each, so the deadline guards the progress of the write, not its
// total length.
type chunkedWriter struct {
	c net.Conn
}

func (w *chunkedWriter) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		piece := p[:min(len(p), writeChunk)]
		if err := w.c.SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil {
			return written, err
		}
		n, err := w.c.Write(piece)
		written += n
		if err != nil {
			return written, err
		}
		p = p[n:]
	}
	return written, nil
}

// writeResult sends a result. A result whose frame would pass the cap is sent as
// result_too_large with the report's counts instead, so the server still learns
// how many findings the image had (D-18).
func writeResult(w io.Writer, res scanwire.ScanResult) error {
	err := scanwire.WriteFrame(w, res)
	if !errors.Is(err, scanwire.ErrFrameTooLarge) {
		return err
	}
	small := scanwire.ScanResult{
		T:      scanwire.TypeScanResult,
		JobID:  res.JobID,
		Error:  scanwire.ErrResultTooLarge,
		Detail: "the report is larger than a result frame may be",
		Counts: res.Counts,
	}
	if res.Report != nil {
		c := res.Report.Counts
		small.Counts = &c
	}
	return scanwire.WriteFrame(w, small)
}

// writeScanResult sends a result and, when the job has an inventory and the result
// frame itself fitted, the inventory behind it: chunks of at most
// scanwire.MaxInventoryChunkFromAgent raw bytes (Seq from 0) and one end frame with
// the size and the SHA-256 (D-08). A result that had to become result_too_large
// sends no inventory, and an empty inventory sends none and no InventorySize.
func writeScanResult(w io.Writer, res scanwire.ScanResult, inventory []byte) error {
	if len(inventory) == 0 || res.Report == nil {
		return writeResult(w, res)
	}
	res.InventorySize = int64(len(inventory))
	if err := scanwire.WriteFrame(w, res); err != nil {
		if errors.Is(err, scanwire.ErrFrameTooLarge) {
			return writeResult(w, res)
		}
		return err
	}
	return writeInventory(w, res.JobID, inventory)
}

// writeInventory writes inventory as chunk frames and an end frame.
func writeInventory(w io.Writer, jobID string, inventory []byte) error {
	seq := 0
	for rest := inventory; len(rest) > 0; seq++ {
		n := min(len(rest), scanwire.MaxInventoryChunkFromAgent)
		chunk := scanwire.ScanInventoryChunk{T: scanwire.TypeScanInventoryChunk, JobID: jobID, Seq: seq, Data: rest[:n]}
		if err := scanwire.WriteFrame(w, chunk); err != nil {
			return err
		}
		rest = rest[n:]
	}
	sum := sha256.Sum256(inventory)
	return scanwire.WriteFrame(w, scanwire.ScanInventoryEnd{
		T:      scanwire.TypeScanInventoryEnd,
		JobID:  jobID,
		Size:   int64(len(inventory)),
		SHA256: hex.EncodeToString(sum[:]),
	})
}

// echoID is the job ID a refusal repeats: the request's own when it is a valid
// one, so a hostile frame cannot make the agent send back 64 KiB of its choosing.
func echoID(id string) string {
	if len(id) >= 1 && len(id) <= scanwire.MaxJobIDLen && jobIDPattern.MatchString(id) {
		return id
	}
	return ""
}

func refusal(jobID, code, detail string) scanwire.ScanResult {
	res := failure(code, detail)
	res.T = scanwire.TypeScanResult
	res.JobID = echoID(jobID)
	return res
}

// validateRequest checks every field of a request. It returns "" when the request
// is well formed, and otherwise a sentence that names the field.
func validateRequest(req scanwire.ScanRequest) string {
	if req.V < 1 {
		return "v: the protocol version must be 1 or later"
	}
	if n := len(req.JobID); n < 1 || n > scanwire.MaxJobIDLen || !jobIDPattern.MatchString(req.JobID) {
		return fmt.Sprintf("jobId: 1 to %d characters of letters, digits, '.', '_' and '-'", scanwire.MaxJobIDLen)
	}
	switch req.Mode {
	case "":
		if req.Image == "" || len(req.Image) > wire.MaxImageLen {
			return fmt.Sprintf("image: 1 to %d characters", wire.MaxImageLen)
		}
		if !imageIDPattern.MatchString(req.Image) {
			if _, err := reference.ParseNormalizedNamed(req.Image); err != nil {
				return "image: not an image reference or an image ID"
			}
		}
	case scanwire.ModeRematch:
		// A rematch names no image: it re-matches the inventory that follows the
		// request, for the config digest and platform the request names (D-08).
		if req.Image != "" {
			return "image: a rematch names no image"
		}
		if !imageIDPattern.MatchString(req.ConfigDigest) {
			return "configDigest: sha256: and 64 lower-case hex characters"
		}
		if req.Platform == "" {
			return "platform: a rematch needs one"
		}
		if req.InventorySize < 1 || req.InventorySize > scanwire.MaxInventoryBytes {
			return fmt.Sprintf("inventorySize: 1 to %d bytes", scanwire.MaxInventoryBytes)
		}
	default:
		return "mode: empty or rematch"
	}
	if req.Platform != "" && (len(req.Platform) > scanwire.MaxPlatformLen || !platformPattern.MatchString(req.Platform)) {
		return "platform: expected os/arch or os/arch/variant"
	}
	if req.BudgetSeconds < 0 {
		return "budgetSeconds: must not be negative"
	}
	if l := req.Limits; l != nil {
		switch {
		case l.MemoryBytes < 0:
			return "limits.memoryBytes: must not be negative"
		case l.NanoCPUs < 0:
			return "limits.nanoCpus: must not be negative"
		case l.MaxImageBytes < 0:
			return "limits.maxImageBytes: must not be negative"
		}
	}
	return ""
}

// Serve serves one scan stream (D-17): it reads one frame, and for a scan request
// answers scan_accepted, scan_progress frames and one scan_result, then closes the
// stream; for a scan_off it answers one scan_off_result. A frame of any other type
// closes the stream. The caller has verified the
// session; on one that is not verified it calls RefuseServe instead.
func (s *Service) Serve(ctx context.Context, st net.Conn) {
	defer func() { _ = st.Close() }()
	w := &chunkedWriter{c: st}

	_ = st.SetReadDeadline(time.Now().Add(readRequestTimeout))
	body, err := scanwire.ReadFrame(st, scanwire.MaxRequestFrameBytes)
	_ = st.SetReadDeadline(time.Time{})
	if err != nil {
		if errors.Is(err, scanwire.ErrFrameTooLarge) || errors.Is(err, scanwire.ErrEmptyFrame) {
			_ = writeResult(w, refusal("", scanwire.ErrInvalidRequest, "the request frame is empty or longer than 64 KiB"))
		}
		return
	}
	typ, err := scanwire.Peek(body)
	if err != nil {
		_ = writeResult(w, refusal("", scanwire.ErrInvalidRequest, "the request is not a frame with a type"))
		return
	}
	switch typ {
	case scanwire.TypeScanRequest:
		s.handleRequest(ctx, st, w, body)
	case scanwire.TypeScanOff:
		s.handleOff(ctx, w, body)
	}
}

// handleOff answers a scan_off: it turns scanning off and says whether the
// container and the volume are gone. The removal is not cut short by the server
// closing the stream; offTimeout bounds it.
func (s *Service) handleOff(ctx context.Context, w io.Writer, body []byte) {
	var off scanwire.ScanOff
	if err := json.Unmarshal(body, &off); err != nil {
		return
	}
	octx, cancel := context.WithTimeout(context.WithoutCancel(ctx), offTimeout)
	defer cancel()
	res := s.Off(octx)
	res.ID = echoID(off.ID)
	_ = scanwire.WriteFrame(w, res)
}

// handleRequest answers one scan request.
func (s *Service) handleRequest(ctx context.Context, st net.Conn, w *chunkedWriter, body []byte) {
	var req scanwire.ScanRequest
	if err := json.Unmarshal(body, &req); err != nil {
		_ = writeResult(w, refusal("", scanwire.ErrInvalidRequest, "the request is not valid JSON"))
		return
	}
	// refuse answers the request with one code and, for a rematch, then takes in
	// the inventory the server is already sending (WR-01): it writes the whole
	// inventory before it reads a byte, and a stream that is closed unread sends
	// no window update, so a refusal over a yamux window of inventory would stall
	// the server's write and the result would never be read.
	refuse := func(code, detail string) {
		_ = writeResult(w, refusal(req.JobID, code, detail))
		if req.Mode == scanwire.ModeRematch {
			drainInventory(st)
		}
	}
	if !s.cfg.On {
		detail := "scanning is turned off on this host"
		if s.cfg.OffReason != "" {
			detail += " (" + s.cfg.OffReason + ")"
		}
		refuse(scanwire.ErrDisabledByHost, detail)
		return
	}
	if msg := validateRequest(req); msg != "" {
		refuse(scanwire.ErrInvalidRequest, msg)
		return
	}
	// A rematch's inventory follows its request on the stream: read it before the
	// reader below takes over the stream.
	var inventory []byte
	if req.Mode == scanwire.ModeRematch {
		if !s.canRematch() {
			// The wrapper in this agent's scanner image has no rematch subcommand.
			refuse(scanwire.ErrInvalidRequest, "this agent's scanner cannot re-match")
			return
		}
		var err error
		inventory, err = readRematchInventory(&deadlineReader{c: st, d: readRequestTimeout}, req)
		// The reader below waits for the server to close its end, with no deadline.
		_ = st.SetReadDeadline(time.Time{})
		if err != nil {
			refuse(scanwire.ErrInvalidRequest, err.Error())
			return
		}
	}

	// The server closing its end ends the request: the reader sees EOF and cancels.
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		_, _ = io.Copy(io.Discard, st)
		cancel()
	}()

	var (
		l   *listener
		e   *entry
		pos int
		res *scanwire.ScanResult
	)
	if req.Mode == scanwire.ModeRematch {
		l, e, pos, res = s.admitRematch(reqCtx, req, inventory)
	} else {
		l, e, pos, res = s.admit(reqCtx, req)
	}
	if res != nil {
		res.T = scanwire.TypeScanResult
		res.JobID = req.JobID
		_ = writeResult(w, *res)
		return
	}
	defer s.detach(e, l)

	if err := scanwire.WriteFrame(w, scanwire.ScanAccepted{T: scanwire.TypeScanAccepted, JobID: req.JobID, QueuePosition: pos}); err != nil {
		return
	}
	s.pump(reqCtx, w, e, l)
}

// maxInventoryWire is the most bytes a rematch inventory takes on the stream: the
// largest inventory as base64 in JSON chunk frames, with a margin for the frame
// fields and the length prefixes.
const maxInventoryWire = (scanwire.MaxInventoryBytes+2)/3*4 + 1<<20

// drainInventory reads and discards what a server sends after a rematch request
// that was refused, until the server closes its end, the stream stays quiet for
// readRequestTimeout, or maxInventoryWire bytes have gone by. It keeps the
// stream's receive window open so the server's writes finish and it reads the
// refusal that is already on the stream.
func drainInventory(st net.Conn) {
	_, _ = io.Copy(io.Discard, io.LimitReader(&deadlineReader{c: st, d: readRequestTimeout}, maxInventoryWire))
}

// sameProgress says whether b adds nothing to a that was already sent: the same
// state and queue position and less than a progress step more bytes.
func sameProgress(a, b scanwire.ScanProgress) bool {
	d := b.Bytes - a.Bytes
	if d < 0 {
		d = -d
	}
	return a.State == b.State && a.QueuePosition == b.QueuePosition && d < progressStep
}

// pump writes the entry's progress to one stream until the result is written, the
// stream breaks or ctx ends. A queued or running job writes a frame at least every
// ProgressEvery (the server's 60 s idle gap).
func (s *Service) pump(ctx context.Context, w io.Writer, e *entry, l *listener) {
	var last *scanwire.ScanProgress
	timer := s.clk.After(ProgressEvery)
	write := func(p scanwire.ScanProgress, force bool) bool {
		if !force && last != nil && sameProgress(*last, p) {
			return true
		}
		if err := scanwire.WriteFrame(w, p); err != nil {
			return false
		}
		last = &p
		timer = s.clk.After(ProgressEvery)
		return true
	}
	flush := func() bool {
		for {
			p, ok := s.nextPending(l)
			if !ok {
				return true
			}
			if !write(p, false) {
				return false
			}
		}
	}
	for {
		if !flush() {
			return
		}
		select {
		case <-e.done:
			// Every state change was queued before done closed.
			if !flush() {
				return
			}
			res := e.result
			res.JobID = l.jobID
			_ = writeScanResult(w, res, e.inventory)
			return
		case <-l.wake:
		case <-timer:
			if !write(s.snapshot(e, l), true) {
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

// RefuseServe answers a scan stream of a session whose server was not verified:
// every scan request and every scan_off gets insecure_session, and nothing runs.
// It stands in for Serve on such a session, as unverifiedMaint does for update and
// uninstall: a spoofed server must not make the agent export an image or remove the
// scanner. It makes no Docker call.
func RefuseServe(st net.Conn, log *slog.Logger) {
	defer func() { _ = st.Close() }()
	w := &chunkedWriter{c: st}
	_ = st.SetReadDeadline(time.Now().Add(readRequestTimeout))
	body, err := scanwire.ReadFrame(st, scanwire.MaxRequestFrameBytes)
	if err != nil {
		return
	}
	typ, err := scanwire.Peek(body)
	if err != nil {
		return
	}
	switch typ {
	case scanwire.TypeScanRequest:
		var req scanwire.ScanRequest
		_ = json.Unmarshal(body, &req)
		_ = writeResult(w, refusal(req.JobID, scanwire.ErrInsecureSession, "the session to the server is not verified; scanning needs a TLS-verified session"))
	case scanwire.TypeScanOff:
		var off scanwire.ScanOff
		_ = json.Unmarshal(body, &off)
		_ = scanwire.WriteFrame(w, scanwire.ScanOffResult{T: scanwire.TypeScanOffResult, ID: echoID(off.ID), Error: scanwire.ErrInsecureSession})
	default:
		return
	}
	if log != nil && refusedWarned.CompareAndSwap(false, true) {
		log.Warn("the server asked the agent to scan an image over a connection that was not verified; the agent refused. Scanning needs a TLS-verified session")
	}
}

// refusedWarned limits the warning above to one per process.
var refusedWarned atomic.Bool
