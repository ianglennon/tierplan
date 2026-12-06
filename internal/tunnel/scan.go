// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package tunnel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/hashicorp/yamux"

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
	// ScanOffTimeout is how long a ScanOff may take in all: the agent removes a
	// container and a volume that holds a vulnerability DB.
	ScanOffTimeout = 2 * time.Minute
	// maxScanOffBytes is the most the server reads from a ScanOff stream.
	maxScanOffBytes = 1 << 20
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
			if progress != nil {
				// A negative position from the agent is no position.
				progress(scanwire.ScanProgress{T: scanwire.TypeScanProgress, JobID: f.JobID, State: scanwire.StateQueued, QueuePosition: max(f.QueuePosition, 0)})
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
			if progress != nil && validProgressState(f.State) {
				f.Bytes, f.QueuePosition = max(f.Bytes, 0), max(f.QueuePosition, 0)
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
	res, err := s.Scan(ctx, req, progress)
	if err == nil && res.Error == scanwire.ErrDBMissing {
		// The agent has no DB it can scan with (a volume that was lost, a first scan before
		// the first sync): offer it one now, under the eligibility of a hello (D-12). The
		// result is the agent's own word that it holds no usable DB, so the view seeded at
		// hello or left by an earlier install is wrong now: reset it, or the build it names
		// reads as current and nothing is offered.
		s.setDB(func(v *dbView) { v.DB, v.BuiltAt = wire.ScanDBAbsent, time.Time{} })
		h.offerDB(s)
	}
	return res, err
}

// ScanOff asks the agent to remove its scanner container and volume, the
// vulnerability DB copy included: one stream of kind wire.StreamKindScan carrying
// one ScanOff frame, answered with one ScanOffResult. It is bounded in all by
// ScanOffTimeout, or by the context's own deadline when that is sooner. An agent
// that reported no scan facts is never asked. It takes one of the session's
// MaxScanOffStreams slots, not a scan slot, so scans in flight never refuse it.
func (s *Session) ScanOff(ctx context.Context) (scanwire.ScanOffResult, error) {
	var zero scanwire.ScanOffResult
	if s == nil {
		return zero, fmt.Errorf("%w: no session", ErrAgentGone)
	}
	if s.Facts.Scan == nil {
		return zero, fmt.Errorf("agent %s: %w", s.AgentID, ErrScanUnsupported)
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return zero, fmt.Errorf("make a scan-off ID: %w", err)
	}
	st, release, err := s.openScan(ctx, true)
	if err != nil {
		return zero, err
	}
	defer release()

	deadline := time.Now().Add(ScanOffTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = st.SetDeadline(deadline)
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if _, err := st.Write([]byte{wire.StreamKindScan}); err != nil {
		return zero, StreamTransport{s: s}.wrap(err)
	}
	if err := scanwire.WriteFrame(st, scanwire.ScanOff{T: scanwire.TypeScanOff, ID: id.String()}); err != nil {
		return zero, StreamTransport{s: s}.wrap(err)
	}
	lr := io.LimitReader(st, maxScanOffBytes)
	for {
		body, err := scanwire.ReadFrame(lr, scanwire.MaxRequestFrameBytes)
		if err != nil {
			return zero, s.scanReadError(ctx, err)
		}
		typ, err := scanwire.Peek(body)
		if err != nil {
			return zero, fmt.Errorf("agent %s sent a scan frame that is not valid: %w", s.AgentID, err)
		}
		if typ != scanwire.TypeScanOffResult {
			continue // another frame type is ignored
		}
		var res scanwire.ScanOffResult
		if err := s.decodeScanFrame(body, &res); err != nil {
			return zero, err
		}
		if res.ID != id.String() {
			continue // not the answer to this request
		}
		return validateOffResult(res), nil
	}
}

// ScanOff runs Session.ScanOff on the live session of agentID. ErrAgentGone when
// the agent has none.
func (h *Hub) ScanOff(ctx context.Context, agentID string) (scanwire.ScanOffResult, error) {
	s := h.Session(agentID)
	if s == nil {
		return scanwire.ScanOffResult{}, fmt.Errorf("agent %s: %w", agentID, ErrAgentGone)
	}
	return s.ScanOff(ctx)
}

// validateOffResult checks the answer of an agent to a ScanOff. A code the server
// does not know reads as a failed removal, and a failed removal is never Removed.
func validateOffResult(res scanwire.ScanOffResult) scanwire.ScanOffResult {
	if res.Error != "" {
		if !scanwire.ValidOffCode(res.Error) {
			res.Error = scanwire.OffErrRemoveFailed
		}
		res.Removed = false
	}
	return res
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
// A ScanOff (off set) takes a ScanOff slot, a scan a scan slot.
func (s *Session) openScan(ctx context.Context, off bool) (st *yamux.Stream, release func(), err error) {
	t := StreamTransport{s: s}
	if s.isGone() {
		return nil, nil, fmt.Errorf("open a stream to agent %s: %w", s.AgentID, ErrAgentGone)
	}
	acquire, free := s.acquireScan, s.releaseScan
	if off {
		acquire, free = s.acquireScanOff, s.releaseScanOff
	}
	if !acquire() {
		if off {
			return nil, nil, fmt.Errorf("agent %s: %w (%d scan-offs are in flight)", s.AgentID, ErrBusy, MaxScanOffStreams)
		}
		return nil, nil, fmt.Errorf("agent %s: %w (%d scans are in flight)", s.AgentID, ErrBusy, MaxScanStreams)
	}
	ys, err := s.ym.OpenStream()
	if err != nil {
		free()
		return nil, nil, t.wrap(err)
	}
	// A cancelled context ends the read at once instead of at the idle gap.
	stop := context.AfterFunc(ctx, func() { _ = ys.SetDeadline(time.Unix(1, 0)) })
	return ys, func() {
		stop()
		_ = ys.Close()
		free()
	}, nil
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

// Caps on the strings of a result. They match what the agent's normaliser cuts to,
// so a report from an honest agent passes through unchanged.
const (
	maxErrCodeEcho = 32  // how much of an unknown error code is named in Detail
	maxFindingID   = 128 // Finding.ID
	maxPkgName     = 256 // Finding.Pkg
	maxVersion     = 128 // Finding.Installed, Finding.Fixed, scanner and OS names
	maxShortText   = 32  // Finding.Status, Finding.PkgType, a CVSS source key
	maxDataSource  = 64  // Finding.DataSource
	maxVector      = 128 // a CVSS vector
	maxDigest      = 80  // a digest ("sha256:" and 64 hex, with room)
	maxPlatform    = 64  // Image.Platform
	maxCVSSScore   = 10.0
)

// validateResult checks the result of an agent, which is authenticated but not
// trusted, and makes it safe to keep and show. It changes f in place and never
// lets what it could not check read as a clean scan:
//
//   - exactly one of Report and Error is set, else the result is scanner_error;
//   - an error code the wire does not define becomes scanner_error;
//   - a report over scanwire.MaxFindings becomes result_too_large, with the counts
//     recomputed from the findings that were read and no report;
//   - every string is stripped of control characters and cut, a severity outside
//     the five is UNKNOWN, the counts are recomputed from the findings, and a
//     negative number is zero (an OOM kill delta of -1 stays: it means unknown).
func validateResult(f *scanwire.ScanResult) {
	f.Detail = cleanText(f.Detail, scanwire.MaxDetailLen, true)
	f.Counts = clampCounts(f.Counts)

	switch {
	case f.Report != nil && f.Error != "":
		f.Report, f.Counts = nil, nil
		f.Error = scanwire.ErrScannerError
		f.Detail = "the agent sent a result with both a report and an error"
		return
	case f.Report == nil && f.Error == "":
		f.Counts = nil
		f.Error = scanwire.ErrScannerError
		f.Detail = "the agent sent a result with neither a report nor an error"
		return
	}

	if f.Report == nil {
		if !scanwire.ValidCode(f.Error) {
			f.Detail = fmt.Sprintf("the agent sent an error code the server does not know: %q", cleanText(f.Error, maxErrCodeEcho, false))
			f.Error = scanwire.ErrScannerError
		}
		if f.Error != scanwire.ErrResultTooLarge {
			f.Counts = nil // only a too-large result carries counts
		}
		return
	}

	r := f.Report
	if len(r.Findings) > scanwire.MaxFindings {
		counts := countFindings(r.Findings)
		f.Report = nil
		f.Error = scanwire.ErrResultTooLarge
		f.Detail = fmt.Sprintf("the report has %d findings, more than the %d the server keeps", len(r.Findings), scanwire.MaxFindings)
		f.Counts = &counts
		return
	}
	cleanReport(r)
}

// cleanReport caps and checks every field of a report in place.
func cleanReport(r *scanwire.Report) {
	r.Image.Ref = cleanText(r.Image.Ref, wire.MaxImageLen, false)
	r.Image.ConfigDigest = cleanText(r.Image.ConfigDigest, maxDigest, false)
	r.Image.ManifestDigest = cleanText(r.Image.ManifestDigest, maxDigest, false)
	r.Image.Platform = cleanText(r.Image.Platform, maxPlatform, false)
	r.Scanner.Name = cleanText(r.Scanner.Name, maxVersion, false)
	r.Scanner.Version = cleanText(r.Scanner.Version, maxVersion, false)
	r.DB.Schema = max(r.DB.Schema, 0)
	if r.OS != nil {
		r.OS.Family = cleanText(r.OS.Family, maxVersion, false)
		r.OS.Name = cleanText(r.OS.Name, maxVersion, false)
	}
	r.DurationMs = max(r.DurationMs, 0)
	r.Stats.BytesReceived = max(r.Stats.BytesReceived, 0)
	r.Stats.PeakMemoryBytes = max(r.Stats.PeakMemoryBytes, 0)
	r.Stats.PeakAnonBytes = max(r.Stats.PeakAnonBytes, 0)
	r.Stats.ContainerPeakBytes = max(r.Stats.ContainerPeakBytes, 0)
	r.Stats.OOMKillDelta = max(r.Stats.OOMKillDelta, -1)

	if r.Findings == nil {
		r.Findings = []scanwire.Finding{}
	}
	for i := range r.Findings {
		fd := &r.Findings[i]
		fd.ID = cleanText(fd.ID, maxFindingID, false)
		fd.Pkg = cleanText(fd.Pkg, maxPkgName, false)
		fd.PkgType = cleanText(fd.PkgType, maxShortText, false)
		fd.Installed = cleanText(fd.Installed, maxVersion, false)
		fd.Fixed = cleanText(fd.Fixed, maxVersion, false)
		fd.Status = cleanText(fd.Status, maxShortText, false)
		fd.DataSource = cleanText(fd.DataSource, maxDataSource, false)
		fd.Severity = cleanSeverity(fd.Severity)
		if len(fd.CVSS) > 0 {
			clean := make(map[string]scanwire.CVSS, len(fd.CVSS))
			for k, v := range fd.CVSS {
				clean[cleanText(k, maxShortText, false)] = cleanCVSS(v)
			}
			fd.CVSS = clean
		}
	}
	r.Counts = countFindings(r.Findings)
}

// cleanCVSS caps the vectors of one source and zeroes a score outside 0 to 10.
func cleanCVSS(c scanwire.CVSS) scanwire.CVSS {
	score := func(v float64) float64 {
		if v >= 0 && v <= maxCVSSScore { // false for NaN as well
			return v
		}
		return 0
	}
	return scanwire.CVSS{
		V2Score: score(c.V2Score), V3Score: score(c.V3Score), V40Score: score(c.V40Score),
		V2Vector: cleanText(c.V2Vector, maxVector, false), V3Vector: cleanText(c.V3Vector, maxVector, false),
		V40Vector: cleanText(c.V40Vector, maxVector, false),
	}
}

// cleanSeverity returns s when it is one of the five severities, UNKNOWN otherwise.
func cleanSeverity(s string) string {
	switch s {
	case "CRITICAL", "HIGH", "MEDIUM", "LOW", "UNKNOWN":
		return s
	}
	return "UNKNOWN"
}

// countFindings counts findings by severity, for findings whose severity is
// already clean or not: anything that is not one of the four named is unknown.
func countFindings(fs []scanwire.Finding) scanwire.Counts {
	var c scanwire.Counts
	for i := range fs {
		switch fs[i].Severity {
		case "CRITICAL":
			c.Critical++
		case "HIGH":
			c.High++
		case "MEDIUM":
			c.Medium++
		case "LOW":
			c.Low++
		default:
			c.Unknown++
		}
	}
	return c
}

// clampCounts returns the counts of a too-large result with negatives zeroed, as a
// pointer, or nil when there were none.
func clampCounts(c *scanwire.Counts) *scanwire.Counts {
	if c == nil {
		return nil
	}
	return &scanwire.Counts{Critical: max(c.Critical, 0), High: max(c.High, 0), Medium: max(c.Medium, 0), Low: max(c.Low, 0), Unknown: max(c.Unknown, 0)}
}

// cleanText makes s valid UTF-8, removes every control character (a newline and a
// tab stay when keepLines is set, for a stderr tail) and every format character
// (Unicode category Cf: the bidi overrides and isolates such as U+202E, and the
// zero-width ones such as U+200B), and cuts it to at most n bytes at a character
// boundary. Package names and versions come from the scanned image, which anyone
// can build, and a format character could make one display as another (IN-02).
func cleanText(s string, n int, keepLines bool) string {
	s = strings.ToValidUTF8(s, "")
	drop := func(r rune) bool {
		if unicode.Is(unicode.Cf, r) {
			return true
		}
		return unicode.IsControl(r) && (!keepLines || r != '\n' && r != '\t')
	}
	if !strings.ContainsFunc(s, drop) && len(s) <= n {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		if drop(r) {
			continue
		}
		if b.Len()+utf8.RuneLen(r) > n {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}
