// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package tunnel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/wire"
)

var (
	// ErrScanUnsupported means the agent reported no scan capability in its
	// handshake (wire.Facts.Scan is nil). No stream is opened to such an agent: an
	// agent older than Phase 30 closes a stream of a kind it does not know. It is
	// never a clean scan; the caller shows the agent as needing an update.
	ErrScanUnsupported = errors.New("the agent is too old to scan; it needs an update")
	// ErrScanIncomplete means the scan stream ended before the agent sent a result.
	ErrScanIncomplete = errors.New("the scan stream ended without a result")
	// ErrInvalidScanRequest means the request failed the server's own check, before
	// any stream was opened.
	ErrInvalidScanRequest = errors.New("the scan request is not valid")
)

const (
	// ScanIdleGap is how long the server waits for the next frame of a scan stream.
	// There is no total deadline: a scan waits in the agent's queue and then runs for
	// minutes, and the agent sends a progress frame at least every 15 s while it
	// does, so silence for this long means the agent is wedged. Every frame renews it.
	ScanIdleGap = 60 * time.Second
	// MaxScanStreamBytes is the most the server reads from one scan stream in all:
	// one result frame at its cap and a megabyte of progress frames around it.
	MaxScanStreamBytes = scanwire.MaxResultFrameBytes + 1<<20
)

// Scan asks the agent to scan one image its host holds: one stream of kind
// wire.StreamKindScan carrying the request, answered with progress frames and one
// result. progress, when not nil, is called for each valid progress frame, with
// the agent's accepted frame reported as a queued progress. Every frame is read
// under a cap and is untrusted. It asks only an agent that reported scan facts in
// its handshake.
func (s *Session) Scan(ctx context.Context, req scanwire.ScanRequest, progress func(scanwire.ScanProgress)) (scanwire.ScanResult, error) {
	var zero scanwire.ScanResult
	if s == nil {
		return zero, fmt.Errorf("%w: no session", ErrAgentGone)
	}
	if s.Facts.Scan == nil {
		return zero, fmt.Errorf("agent %s: %w", s.AgentID, ErrScanUnsupported)
	}
	if err := validateScanRequest(req); err != nil {
		return zero, err
	}
	req.T = scanwire.TypeScanRequest
	req.V = scanwire.ProtoVersion
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	st, release, err := s.openScan(ctx)
	if err != nil {
		return zero, err
	}
	defer release()

	if _, err := st.Write([]byte{wire.StreamKindScan}); err != nil {
		return zero, StreamTransport{s: s}.wrap(err)
	}
	if err := scanwire.WriteFrame(st, req); err != nil {
		return zero, StreamTransport{s: s}.wrap(err)
	}
	lr := io.LimitReader(st, MaxScanStreamBytes)
	for {
		_ = st.SetReadDeadline(time.Now().Add(s.scanGap()))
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
			if progress != nil {
				progress(scanwire.ScanProgress{T: scanwire.TypeScanProgress, JobID: f.JobID, State: scanwire.StateQueued, QueuePosition: f.QueuePosition})
			}
		case scanwire.TypeScanProgress:
			var f scanwire.ScanProgress
			if err := s.decodeScanFrame(body, &f); err != nil {
				return zero, err
			}
			if err := s.checkJob(req.JobID, f.JobID); err != nil {
				return zero, err
			}
			// Progress is advisory: a state the server does not know is no news.
			if progress != nil && validProgressState(f.State) {
				progress(f)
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
			return f, nil
		default:
			// A frame type this server does not know is ignored, so a later agent can
			// add one.
		}
	}
}

// Scan runs Session.Scan on the live session of agentID. ErrAgentGone when the
// agent has none.
func (h *Hub) Scan(ctx context.Context, agentID string, req scanwire.ScanRequest, progress func(scanwire.ScanProgress)) (scanwire.ScanResult, error) {
	s := h.Session(agentID)
	if s == nil {
		return scanwire.ScanResult{}, fmt.Errorf("agent %s: %w", agentID, ErrAgentGone)
	}
	return s.Scan(ctx, req, progress)
}

// scanGap is the idle gap this session applies.
func (s *Session) scanGap() time.Duration {
	if s.scanIdleGap > 0 {
		return s.scanIdleGap
	}
	return ScanIdleGap
}

// openScan takes a slot, opens one stream to the agent and arms the cancel. The
// returned release closes the stream, disarms the cancel and gives the slot back.
func (s *Session) openScan(ctx context.Context) (st scanStream, release func(), err error) {
	t := StreamTransport{s: s}
	if s.isGone() {
		return nil, nil, fmt.Errorf("open a stream to agent %s: %w", s.AgentID, ErrAgentGone)
	}
	if !s.acquire() {
		return nil, nil, fmt.Errorf("agent %s: %w (%d requests are in flight)", s.AgentID, ErrBusy, MaxSessionStreams)
	}
	ys, err := s.ym.OpenStream()
	if err != nil {
		s.releaseStream()
		return nil, nil, t.wrap(err)
	}
	// A cancelled context ends the read at once instead of at the idle gap.
	stop := context.AfterFunc(ctx, func() { _ = ys.SetDeadline(time.Unix(1, 0)) })
	return ys, func() {
		stop()
		_ = ys.Close()
		s.releaseStream()
	}, nil
}

// scanStream is the part of a yamux stream a scan exchange uses.
type scanStream interface {
	io.ReadWriter
	SetReadDeadline(time.Time) error
}

// scanReadError turns the error of a failed frame read into the one Scan returns.
func (s *Session) scanReadError(ctx context.Context, err error) error {
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	switch {
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return s.mark(fmt.Errorf("agent %s: %w: %w", s.AgentID, ErrScanIncomplete, err))
	case errors.Is(err, scanwire.ErrFrameTooLarge):
		return fmt.Errorf("agent %s: %w: %w", s.AgentID, ErrTooLarge, err)
	}
	return s.mark(fmt.Errorf("read the scan of agent %s: %w", s.AgentID, err))
}

// decodeScanFrame decodes one frame body into v.
func (s *Session) decodeScanFrame(body []byte, v any) error {
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("agent %s sent a scan frame that is not valid: %w", s.AgentID, err)
	}
	return nil
}

// checkJob refuses a frame for another job: the stream carries one.
func (s *Session) checkJob(want, got string) error {
	if got != want {
		return fmt.Errorf("agent %s answered a scan with a frame for another job", s.AgentID)
	}
	return nil
}

// validProgressState reports whether s is a progress state the server knows.
func validProgressState(s string) bool {
	switch s {
	case scanwire.StateQueued, scanwire.StateExporting, scanwire.StateScanning:
		return true
	}
	return false
}

// validateScanRequest is the server's own check of a request, before it is sent.
func validateScanRequest(req scanwire.ScanRequest) error {
	if n := len(req.JobID); n < 1 || n > scanwire.MaxJobIDLen {
		return fmt.Errorf("%w: the job ID must be 1 to %d characters", ErrInvalidScanRequest, scanwire.MaxJobIDLen)
	}
	for _, r := range req.JobID {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-'
		if !ok {
			return fmt.Errorf("%w: the job ID may hold only letters, digits, '.', '_' and '-'", ErrInvalidScanRequest)
		}
	}
	if req.Image == "" || len(req.Image) > wire.MaxImageLen {
		return fmt.Errorf("%w: the image must be 1 to %d bytes", ErrInvalidScanRequest, wire.MaxImageLen)
	}
	if len(req.Platform) > scanwire.MaxPlatformLen {
		return fmt.Errorf("%w: the platform is longer than %d bytes", ErrInvalidScanRequest, scanwire.MaxPlatformLen)
	}
	if req.BudgetSeconds < 0 {
		return fmt.Errorf("%w: the budget is negative", ErrInvalidScanRequest)
	}
	if l := req.Limits; l != nil && (l.MemoryBytes < 0 || l.NanoCPUs < 0 || l.MaxImageBytes < 0) {
		return fmt.Errorf("%w: a limit is negative", ErrInvalidScanRequest)
	}
	return nil
}

// validateResult is where the result of an agent is checked. Task 3 fills it in.
func validateResult(*scanwire.ScanResult) {}
