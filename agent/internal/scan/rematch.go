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
	"net"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/ianglennon/tierplan/proto/scanwire"
)

// rematchInput is the piece size the inventory goes into the scanner's stdin in.
const rematchInput = 64 << 10

// deadlineReader reads from a connection under a read deadline renewed before every
// read, so a server that stops sending cannot hold the stream, and a long inventory
// is not cut by a deadline meant for one frame.
type deadlineReader struct {
	c net.Conn
	d time.Duration
}

func (r *deadlineReader) Read(p []byte) (int, error) {
	if err := r.c.SetReadDeadline(time.Now().Add(r.d)); err != nil {
		return 0, err
	}
	return r.c.Read(p)
}

// readRematchInventory reads the inventory that follows a rematch request: chunk
// frames (Seq from 0, strictly ascending, each of 1 to MaxInventoryChunkToAgent raw
// bytes) and then one end frame whose size and SHA-256 match what arrived and what
// the request announced (D-08). Every frame is read under the 64 KiB request cap,
// which does not by itself enforce the 32 KiB chunk cap (the base64 of 32 KiB is
// about 43.7 KB, so a chunk of up to about 48 KiB fits a frame), so the chunk size
// is checked here (T-32-17). Any violation is an error whose text goes to the
// server as the detail of invalid_request.
func readRematchInventory(r io.Reader, req scanwire.ScanRequest) ([]byte, error) {
	size := req.InventorySize
	if size < 1 || size > scanwire.MaxInventoryBytes {
		return nil, fmt.Errorf("the inventory size %d is outside 1 to %d", size, scanwire.MaxInventoryBytes)
	}
	// The buffer grows as chunks arrive: a request that announces 8 MiB and sends
	// nothing holds no more than it has sent.
	buf := make([]byte, 0, min(size, int64(scanwire.MaxInventoryChunkToAgent)))
	next := 0
	for {
		body, err := scanwire.ReadFrame(r, scanwire.MaxRequestFrameBytes)
		switch {
		case errors.Is(err, scanwire.ErrFrameTooLarge):
			return nil, errors.New("an inventory frame is longer than 64 KiB")
		case errors.Is(err, scanwire.ErrEmptyFrame):
			return nil, errors.New("an inventory frame is empty")
		case err != nil:
			return nil, errors.New("the inventory ended before its end frame")
		}
		typ, err := scanwire.Peek(body)
		if err != nil {
			return nil, errors.New("an inventory frame has no type")
		}
		switch typ {
		case scanwire.TypeScanInventoryChunk:
			var c scanwire.ScanInventoryChunk
			if json.Unmarshal(body, &c) != nil {
				return nil, errors.New("an inventory chunk is not valid JSON")
			}
			switch {
			case c.JobID != req.JobID:
				return nil, errors.New("an inventory chunk names another job")
			case c.Seq != next:
				return nil, fmt.Errorf("an inventory chunk is out of order: seq %d where %d is next", c.Seq, next)
			case len(c.Data) == 0:
				return nil, errors.New("an inventory chunk is empty")
			case len(c.Data) > scanwire.MaxInventoryChunkToAgent:
				return nil, fmt.Errorf("an inventory chunk of %d bytes is over the %d byte cap", len(c.Data), scanwire.MaxInventoryChunkToAgent)
			case int64(len(buf))+int64(len(c.Data)) > size:
				return nil, fmt.Errorf("the inventory is longer than the %d bytes the request announced", size)
			}
			buf = append(buf, c.Data...)
			next++
		case scanwire.TypeScanInventoryEnd:
			var e scanwire.ScanInventoryEnd
			if json.Unmarshal(body, &e) != nil {
				return nil, errors.New("the inventory end frame is not valid JSON")
			}
			sum := sha256.Sum256(buf)
			switch {
			case e.JobID != req.JobID:
				return nil, errors.New("the inventory end frame names another job")
			case int64(len(buf)) != size:
				return nil, fmt.Errorf("the inventory end frame came after %d of the %d announced bytes", len(buf), size)
			case e.Size != size:
				return nil, fmt.Errorf("the inventory end frame says %d bytes, the request %d", e.Size, size)
			case !scanwire.ValidSHA256Hex(e.SHA256) || e.SHA256 != hex.EncodeToString(sum[:]):
				return nil, errors.New("the inventory does not match the SHA-256 of its end frame")
			}
			return buf, nil
		default:
			return nil, errors.New("an inventory frame is neither a chunk nor an end frame")
		}
	}
}

// admitRematch queues a rematch whose inventory was read and checked. It takes a
// slot in the agent's own queue like a scan, and never asks the engine about an
// image: there is none. Two rematches of the same inventory, key and limits join.
func (s *Service) admitRematch(ctx context.Context, req scanwire.ScanRequest, inventory []byte) (*listener, *entry, int, *scanwire.ScanResult) {
	cctx, cancel := context.WithTimeout(ctx, engineCallTimeout)
	defer cancel()
	sum := sha256.Sum256(inventory)
	return s.enqueue(cctx, req, inventory, func(eff Effective) string {
		return fmt.Sprintf("rematch\x00%s\x00%s\x00%x\x00%+v", req.ConfigDigest, req.Platform, sum, eff)
	})
}

// runRematch re-matches an inventory in the scanner container containerID: it runs
// the wrapper's rematch subcommand with the inventory on stdin, and no image is
// exported. The report's config digest and platform are the request's (D-09a), and
// the job ends as a scan does: with a report or exactly one error code, under the
// same budget, hard deadline, kill and trailer handling.
func (s *Service) runRematch(ctx context.Context, containerID string, j job, inventory []byte) jobResult {
	started := s.clk.Now()
	req := j.req
	finish := func(res scanwire.ScanResult) jobResult {
		res.T = scanwire.TypeScanResult
		res.JobID = req.JobID
		return jobResult{Result: res}
	}
	name, err := jobName()
	if err != nil {
		return finish(failure(scanwire.ErrScannerError, "make the job name: "+err.Error()))
	}
	sum := sha256.Sum256(inventory)
	cmd := []string{
		scannerBinary, "rematch",
		"--job", name,
		"--budget", j.eff.Budget.String(),
		"--size", strconv.Itoa(len(inventory)),
		"--sha256", hex.EncodeToString(sum[:]),
		"--reserve", strconv.Itoa(Reserve),
		"--db-schema", strconv.Itoa(s.pin.DBSchema),
	}
	env := []string{
		"GOMEMLIMIT=" + strconv.FormatInt(j.eff.GoMemLimit, 10),
		"HOME=" + scannerHome,
	}
	execID, err := s.eng.ExecCreate(ctx, containerID, cmd, env)
	if err != nil {
		return finish(failure(scanwire.ErrScannerError, "start the rematch: "+err.Error()))
	}
	conn, err := s.eng.ExecAttach(ctx, execID)
	if err != nil {
		return finish(failure(scanwire.ErrScannerError, "attach to the rematch: "+err.Error()))
	}
	defer func() { _ = conn.Close() }()

	j.report(scanwire.StateScanning, 0)
	feed := func(_ context.Context, sent *atomic.Int64) feedResult {
		fr := feedResult{identity: func() teeResult {
			return teeResult{config: req.ConfigDigest, platform: req.Platform}
		}}
		for rest := inventory; len(rest) > 0; {
			n, werr := conn.Write(rest[:min(len(rest), rematchInput)])
			sent.Add(int64(n))
			if werr != nil {
				fr.copyErr = werr
				break
			}
			rest = rest[n:]
		}
		// The scanner must see the end of its input whatever happened, or it waits
		// for it until its budget runs out.
		if err := conn.CloseWrite(); err != nil && fr.copyErr == nil {
			fr.copyErr = err
		}
		return fr
	}
	return s.drive(ctx, containerID, execID, conn, j, started, driveOptions{sbom: true, rematch: true, feed: feed})
}
