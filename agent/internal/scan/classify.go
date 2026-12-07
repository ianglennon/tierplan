// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ianglennon/tierplan/agent/internal/scan/normalise"
	"github.com/ianglennon/tierplan/proto/scanwire"
)

// classifyInput is everything the job runner learned about how a scan ended.
type classifyInput struct {
	// deadline is true when the agent's hard deadline fired.
	deadline bool
	// exportErr is the error of getting the image out of the engine (inspect or
	// save); a not-found one means the image is gone.
	exportErr error
	// copyErr is the error of streaming the image into the scanner.
	copyErr error
	// exit is the exec's exit code, -1 when it could not be read.
	exit    int
	trailer *scanwire.Trailer
	start   *scanwire.Start
	// oomNow is the container's oom_kill count read after the wrapper died, -1
	// when it is unknown or was not asked for.
	oomNow  int64
	normErr error
	report  *scanwire.Report
	// tail is the cleaned stderr tail (parseStderr).
	tail string
	// rematch is true for a job that sent an inventory, not an image.
	rematch bool
}

// The most the agent keeps of the scanner's stderr, and what it cuts a detail to.
const (
	stderrTailBytes = 2048
	// maxStderrLine bounds one stderr line while it is collected, so a line with
	// no newline cannot grow without limit.
	maxStderrLine = 8 << 10
)

// classify turns the outcome of one job into the ScanResult's content: a report,
// or exactly one error code (D-09). It never maps a failure to a report, and a
// report is accepted only when the scanner exited 0, the image export completed
// and the trailer says what DB was used.
func classify(in classifyInput) scanwire.ScanResult {
	fail := failure

	if in.deadline {
		return fail(scanwire.ErrTimeout, "the scan did not finish before the agent's deadline")
	}
	if in.exportErr != nil && errors.Is(in.exportErr, ErrNotFound) {
		return fail(scanwire.ErrImageGone, "the image is no longer on this host")
	}
	if errors.Is(in.copyErr, errImageTooLarge) {
		// The agent cut the stream at the image cap: whatever the scanner made of
		// the cut input, the cause is the size (IN-03).
		return fail(scanwire.ErrTooLarge, "the image is larger than the most this host scans; the agent stopped streaming it")
	}
	if in.trailer != nil && in.trailer.Error != "" {
		code := in.trailer.Error
		if !scanwire.ValidCode(code) {
			code = scanwire.ErrScannerError
		}
		return fail(code, in.tail)
	}
	if in.exit == 137 || (in.trailer != nil && in.trailer.Signal == "killed") {
		switch delta := oomDelta(in); {
		case delta > 0:
			return fail(scanwire.ErrResourceLimit, "the scanner ran out of memory")
		case delta < 0:
			return fail(scanwire.ErrScannerError, "the scanner was killed and the OOM counter could not be read")
		default:
			return fail(scanwire.ErrScannerError, joinDetail("the scanner was killed", in.tail))
		}
	}
	if err := errors.Join(in.exportErr, in.copyErr); err != nil {
		// The agent never accepts a result for an image that did not go in whole.
		what := "the image export did not complete: "
		if in.rematch {
			what = "the inventory did not reach the scanner whole: "
		}
		return fail(scanwire.ErrScannerError, joinDetail(what+err.Error(), in.tail))
	}
	if in.exit != 0 {
		what := fmt.Sprintf("the scanner exited with status %d", in.exit)
		if in.exit < 0 {
			what = "the scanner's exit status could not be read"
		}
		return fail(scanwire.ErrScannerError, joinDetail(what, in.tail))
	}
	if in.normErr != nil {
		var many *normalise.TooManyFindingsError
		switch {
		case errors.As(in.normErr, &many):
			res := fail(scanwire.ErrResultTooLarge, many.Error())
			counts := many.Counts
			res.Counts = &counts
			return res
		case errors.Is(in.normErr, normalise.ErrRawTooLarge):
			return fail(scanwire.ErrResultTooLarge, in.normErr.Error())
		default:
			return fail(scanwire.ErrScannerError, joinDetail(in.normErr.Error(), in.tail))
		}
	}
	if in.report == nil {
		return fail(scanwire.ErrScannerError, joinDetail("the scanner produced no result", in.tail))
	}
	if in.trailer == nil {
		return fail(scanwire.ErrScannerError, joinDetail("the scanner ended without its trailer", in.tail))
	}
	return scanwire.ScanResult{Report: in.report}
}

// oomDelta is the change in the container's oom_kill count over the job, -1 when
// it cannot be known. The wrapper's own trailer is preferred; when the wrapper
// itself was killed there is none, and the count read afterwards is set against
// the one it printed at the start.
func oomDelta(in classifyInput) int64 {
	if in.trailer != nil {
		return int64(in.trailer.OOMKillDelta)
	}
	if in.start == nil || in.start.OOMKill < 0 || in.oomNow < 0 {
		return -1
	}
	return in.oomNow - in.start.OOMKill
}

// failure is a result that carries one error code and a detail cut to the wire
// limit.
func failure(code, detail string) scanwire.ScanResult {
	return scanwire.ScanResult{Error: code, Detail: cutDetail(detail)}
}

func joinDetail(what, tail string) string {
	if tail == "" {
		return what
	}
	return what + ": " + tail
}

// cutDetail keeps at most scanwire.MaxDetailLen bytes, cut on a character
// boundary.
func cutDetail(s string) string {
	if len(s) <= scanwire.MaxDetailLen {
		return s
	}
	s = s[:scanwire.MaxDetailLen]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// parseStderr reads the scanner's demultiplexed stderr. start is the first line
// with the start prefix, because the wrapper prints it before anything else and a
// later line (text from the image that Trivy logged) must not replace it; trailer
// is the last line with the trailer prefix, because the wrapper prints it last.
// Lines that carry a prefix but are not valid JSON are ignored. tail is the rest,
// the prefixed lines removed, control characters stripped, cut to the last
// scanwire.MaxDetailLen bytes.
func parseStderr(b []byte) (start *scanwire.Start, trailer *scanwire.Trailer, tail string) {
	var rest bytes.Buffer
	for line := range bytes.SplitSeq(b, []byte("\n")) {
		switch {
		case bytes.HasPrefix(line, []byte(scanwire.StartPrefix)):
			if start != nil {
				continue
			}
			var s scanwire.Start
			if json.Unmarshal(line[len(scanwire.StartPrefix):], &s) == nil {
				start = &s
			}
		case bytes.HasPrefix(line, []byte(scanwire.TrailerPrefix)):
			var t scanwire.Trailer
			if json.Unmarshal(line[len(scanwire.TrailerPrefix):], &t) == nil {
				trailer = &t
			}
		default:
			rest.Write(line)
			rest.WriteByte('\n')
		}
	}
	return start, trailer, cleanTail(rest.String())
}

// cleanTail strips control characters (a newline becomes a space, so the detail is
// one line), collapses the blanks and keeps the last scanwire.MaxDetailLen bytes.
func cleanTail(s string) string {
	s = strings.ToValidUTF8(s, "?")
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t' || r == '\r':
			return ' '
		case unicode.IsControl(r):
			return -1
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > scanwire.MaxDetailLen {
		s = s[len(s)-scanwire.MaxDetailLen:]
		for len(s) > 0 && !utf8.RuneStart(s[0]) {
			s = s[1:]
		}
	}
	return s
}

// stderrSink collects the scanner's stderr in bounded memory: the first start
// line, the last trailer line, and the last stderrTailBytes of every other line.
// Its Write never fails, so the demultiplexer is never held up by it.
type stderrSink struct {
	line    []byte // the line being collected, at most maxStderrLine bytes
	over    bool   // the current line passed maxStderrLine; the rest is dropped
	start   []byte
	trailer []byte
	tail    []byte
}

func (s *stderrSink) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		chunk := p
		if i >= 0 {
			chunk = p[:i]
		}
		if room := maxStderrLine - len(s.line); !s.over {
			if len(chunk) > room {
				s.line = append(s.line, chunk[:room]...)
				s.over = true
			} else {
				s.line = append(s.line, chunk...)
			}
		}
		if i < 0 {
			break
		}
		s.endLine()
		p = p[i+1:]
	}
	return n, nil
}

func (s *stderrSink) endLine() {
	line := s.line
	switch {
	case bytes.HasPrefix(line, []byte(scanwire.StartPrefix)):
		if s.start == nil {
			s.start = bytes.Clone(line)
		}
	case bytes.HasPrefix(line, []byte(scanwire.TrailerPrefix)):
		s.trailer = bytes.Clone(line)
	default:
		s.tail = append(s.tail, line...)
		s.tail = append(s.tail, '\n')
		if len(s.tail) > stderrTailBytes {
			s.tail = bytes.Clone(s.tail[len(s.tail)-stderrTailBytes:])
		}
	}
	s.line, s.over = s.line[:0], false
}

// bytes returns what was collected in a form parseStderr reads: the start line,
// the tail, then the trailer. A final line with no newline counts as a line.
func (s *stderrSink) bytes() []byte {
	if len(s.line) > 0 {
		s.endLine()
	}
	var out bytes.Buffer
	if s.start != nil {
		out.Write(s.start)
		out.WriteByte('\n')
	}
	out.Write(s.tail)
	if s.trailer != nil {
		out.Write(s.trailer)
		out.WriteByte('\n')
	}
	return out.Bytes()
}
