// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"bufio"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"

	"github.com/ianglennon/tierplan/agent/internal/scan/normalise"
	"github.com/ianglennon/tierplan/proto/scanwire"
)

// scannerBinary is the wrapper in the scanner image.
const scannerBinary = "/usr/local/bin/tierplan-scanner"

const (
	// progressStep is how many streamed bytes pass between progress reports.
	progressStep = 1 << 20
	// execPollInterval and execPollMax bound the wait for an exec to report that it
	// stopped running after its stream ended: 100 polls of 50 ms is 5 s (Pitfall 1).
	execPollInterval = 50 * time.Millisecond
	execPollMax      = 100
	// cancelPollInterval is how often a cancelled job asks whether its exec ended.
	cancelPollInterval = time.Second
	// killTimeout bounds the clean-up after the hard deadline.
	killTimeout = 30 * time.Second
	// statsTimeout bounds the OOM counter read.
	statsTimeout = 10 * time.Second
	// maxStatsOutput bounds what the stats exec may print.
	maxStatsOutput = 4 << 10
)

// errAborted ends the pipes of a job that was cut short.
var errAborted = errors.New("scan: the job was stopped")

// Clock is the time the scan code waits on. Tests inject a fake, so no test waits
// on real time.
type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

type realClock struct{}

func (realClock) Now() time.Time                         { return time.Now() }
func (realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// job is one scan to run.
type job struct {
	req scanwire.ScanRequest
	eff Effective
	// progress is called with the job's state while it runs; nil is allowed. It
	// is called from the export goroutine and must not block.
	progress func(scanwire.ScanProgress)
	// beforeKill, if set, is called when the hard deadline passed and before the
	// container is killed, so the service can mark the other jobs in it as stopped
	// before the kill ends them (D-08, D-09a).
	beforeKill func()
	// afterKill, if set, is called once the container was killed and removed, after
	// a beforeKill.
	afterKill func()
	// stopped, if set, closes when the job is ended on purpose (scan_off, Stop,
	// another job's deadline): the container is going, so a cancelled job does not
	// hold its slot until its exec ends. Nil means it is never ended so.
	stopped <-chan struct{}
}

// kill runs the container kill between the job's beforeKill and afterKill.
func (j job) kill(do func()) {
	if j.beforeKill != nil {
		j.beforeKill()
	}
	do()
	if j.afterKill != nil {
		j.afterKill()
	}
}

func (j job) report(state string, bytes int64) {
	if j.progress == nil {
		return
	}
	j.progress(scanwire.ScanProgress{
		T:     scanwire.TypeScanProgress,
		JobID: j.req.JobID,
		State: state,
		Bytes: bytes,
	})
}

// jobResult is how a job ended. ContainerKilled is true when the agent killed and
// removed the scanner container at its hard deadline, so every other job in it was
// lost too.
type jobResult struct {
	Result          scanwire.ScanResult
	ContainerKilled bool
	// Trailer is the wrapper's trailer when the job got as far as reading one; it
	// says what DB the scan used (D-19a).
	Trailer *scanwire.Trailer
	// Inventory is the gzip CycloneDX inventory the wrapper printed ahead of the
	// report, kept only for a job that ended with a report; nil when there was none.
	Inventory []byte
}

// jobName makes the scanner's job directory name. The agent generates it: the
// server's job ID never reaches a path in the sandbox (T-30-34), and a wire ID the
// wrapper's ^[a-z0-9-]{1,64}$ rule refuses ("Job_1.x", "..") still scans (SV-04).
// It is random, so two jobs in flight never share a name; the wire keeps the
// server's ID.
func jobName() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "j-" + hex.EncodeToString(b[:]), nil
}

// imageSlack is how far past the job's MaxImageBytes the agent keeps streaming:
// the wrapper refuses an image over the cap first, with its own detail, and the
// agent's cut is the backstop for a wrapper that does not (IN-03).
const imageSlack = 1 << 20

// errImageTooLarge ends an export that passed the job's image cap.
var errImageTooLarge = errors.New("scan: the image is larger than the most this host scans")

// countWriter counts what it forwards and reports every progressStep bytes. A
// write that would take the total past limit (when above zero) fails with
// errImageTooLarge and forwards nothing. It has no ReadFrom, so io.CopyBuffer
// keeps to its fixed buffer.
type countWriter struct {
	w      io.Writer
	n      *atomic.Int64
	next   int64
	limit  int64
	onStep func(total int64)
}

func (c *countWriter) Write(p []byte) (int, error) {
	if c.limit > 0 && c.n.Load()+int64(len(p)) > c.limit {
		return 0, errImageTooLarge
	}
	n, err := c.w.Write(p)
	if total := c.n.Add(int64(n)); total >= c.next {
		c.next = total + progressStep
		c.onStep(total)
	}
	return n, err
}

// feedResult is how a job's input ended: what the engine or the copy failed with,
// and, when an image was exported, what the tee read from it.
type feedResult struct {
	exportErr error
	copyErr   error
	// identity waits for the end of the input and returns the identity the report
	// is keyed by: what the tee found in an exported tar, or the rematch request's
	// own. It is nil when the input never got that far (a failed export).
	identity func() teeResult
}

// feeder streams a job's input into the exec's stdin and always closes the write
// side. It counts the bytes it sent in sent.
type feeder func(ctx context.Context, sent *atomic.Int64) feedResult

// driveOptions says how drive reads the exec's output.
type driveOptions struct {
	// ref is the report's image reference ("" for a rematch).
	ref string
	// platform is the platform the report names when the exported image names none
	// and the output is an sbom's.
	platform string
	// inventory says stdout may start with the wrapper's inventory section, which
	// drive reads and keeps (a full scan, D-07).
	inventory bool
	// sbom says the report is `trivy sbom`'s, so its identity is the agent's own
	// (D-09a); a full scan also takes it when the inventory section was there.
	sbom bool
	// rematch says the input is an inventory, not an image, for the wording of a
	// failed transfer.
	rematch bool
	// feed supplies the exec's input.
	feed feeder
}

// runJob scans one image the host's engine holds, in the scanner container
// containerID: it exports the image from the agent's own engine, streams it into
// an exec of the wrapper, reads the report from the exec's stdout and the facts
// from its stderr, and classifies the end (D-01, D-09, D-10). It ends every job
// with a report or exactly one error code, and kills the container at the hard
// deadline (D-08).
func (s *Service) runJob(ctx context.Context, containerID, apiVersion string, j job) jobResult {
	started := s.clk.Now()
	req := j.req
	finish := func(res scanwire.ScanResult, killed bool) jobResult {
		res.T = scanwire.TypeScanResult
		res.JobID = req.JobID
		return jobResult{Result: res, ContainerKilled: killed}
	}

	info, err := s.eng.ImageInspect(ctx, req.Image)
	if err != nil {
		return finish(classify(classifyInput{exportErr: err}), false)
	}
	name, err := jobName()
	if err != nil {
		return finish(failure(scanwire.ErrScannerError, "make the job name: "+err.Error()), false)
	}

	cmd := []string{
		scannerBinary, "scan",
		"--job", name,
		"--budget", j.eff.Budget.String(),
		"--max-bytes", strconv.FormatInt(j.eff.MaxImageBytes, 10),
		"--reserve", strconv.Itoa(Reserve),
		"--estimate", strconv.FormatInt(info.Size, 10),
		"--db-schema", strconv.Itoa(s.pin.DBSchema),
	}
	env := []string{
		"GOMEMLIMIT=" + strconv.FormatInt(j.eff.GoMemLimit, 10),
		"HOME=" + scannerHome,
	}
	execID, err := s.eng.ExecCreate(ctx, containerID, cmd, env)
	if err != nil {
		return finish(failure(scanwire.ErrScannerError, "start the scan: "+err.Error()), false)
	}
	conn, err := s.eng.ExecAttach(ctx, execID)
	if err != nil {
		return finish(failure(scanwire.ErrScannerError, "attach to the scan: "+err.Error()), false)
	}
	defer func() { _ = conn.Close() }()

	saveRef, platform := saveOptions(apiVersion, req.Platform, req.Image, info.ID)

	// Export: the image goes from the engine, through the manifest tee, into the
	// exec's stdin in fixed 64 KiB pieces, and the stdin is closed at the end.
	feed := func(exportCtx context.Context, sent *atomic.Int64) feedResult {
		var fr feedResult
		j.report(scanwire.StateExporting, 0)
		rc, err := s.eng.ImageSave(exportCtx, saveRef, platform)
		if err != nil {
			fr.exportErr = err
			_ = conn.CloseWrite()
			return fr
		}
		defer func() { _ = rc.Close() }()
		tee, result := identityTee(rc)
		fr.identity = result
		cw := &countWriter{w: conn, n: sent, onStep: func(total int64) { j.report(scanwire.StateExporting, total) }}
		if j.eff.MaxImageBytes > 0 {
			cw.limit = j.eff.MaxImageBytes + imageSlack
		}
		if _, err := io.CopyBuffer(cw, tee, make([]byte, 64<<10)); err != nil {
			fr.copyErr = err
		}
		// The scanner must see the end of its input whatever happened, or it waits
		// for it until its budget runs out.
		if err := conn.CloseWrite(); err != nil && fr.copyErr == nil {
			fr.copyErr = err
		}
		if fr.copyErr == nil {
			j.report(scanwire.StateScanning, sent.Load())
		}
		return fr
	}
	return s.drive(ctx, containerID, execID, conn, j, started, driveOptions{
		ref:       req.Image,
		platform:  req.Platform,
		inventory: true,
		// A two-step wrapper's report is an sbom's even when its inventory was too
		// big to send and so has no section ahead of it.
		sbom: s.canRematch(),
		feed: feed,
	})
}

// drive runs one exec of the wrapper whose input opts.feed supplies: it reads the
// exec's multiplexed output, waits for the end under the job's budget, deadline
// and cancellation, and classifies how it ended. A scan and a rematch end the same
// way, so both go through it.
func (s *Service) drive(ctx context.Context, containerID, execID string, conn ExecConn, j job, started time.Time, opts driveOptions) jobResult {
	req := j.req
	finish := func(res scanwire.ScanResult, killed bool) jobResult {
		res.T = scanwire.TypeScanResult
		res.JobID = req.JobID
		return jobResult{Result: res, ContainerKilled: killed}
	}

	var (
		sent       atomic.Int64
		fr         feedResult
		exportDone = make(chan struct{})
	)
	exportCtx, cancelExport := context.WithCancel(ctx)
	defer cancelExport()
	go func() {
		defer close(exportDone)
		fr = opts.feed(exportCtx, &sent)
	}()

	// Output: the exec's multiplexed stream splits into stdout, which feeds the
	// normaliser as it arrives, and stderr, of which only the start and trailer
	// lines and a short tail are kept.
	var (
		stdoutR, stdoutW = io.Pipe()
		sink             = &stderrSink{}
		demuxErr         error
		demuxDone        = make(chan struct{})
	)
	go func() {
		defer close(demuxDone)
		_, demuxErr = stdcopy.StdCopy(stdoutW, sink, conn)
		_ = stdoutW.CloseWithError(demuxErr)
		// The exec has ended, so the input can no longer be consumed: do not leave
		// the feed waiting on a scanner that has gone.
		_ = conn.Close()
		cancelExport()
	}()

	var (
		rep       *scanwire.Report
		inventory []byte
		normErr   error
		normDone  = make(chan struct{})
	)
	go func() {
		defer close(normDone)
		// Wait for the feed so the identity is known; the scanner prints nothing on
		// stdout before it has read its whole input.
		<-exportDone
		defer func() { _, _ = io.Copy(io.Discard, stdoutR) }()
		if fr.identity == nil {
			// The input never got as far as an identity (a failed export).
			return
		}
		id := fr.identity()
		if id.err != nil {
			normErr = fmt.Errorf("the exported image has no readable identity: %w", id.err)
			return
		}
		in := normalise.Input{
			Ref:            opts.ref,
			ConfigDigest:   id.config,
			ManifestDigest: id.manifest,
			Platform:       cmp.Or(id.platform, opts.platform),
			FromSBOM:       opts.sbom,
		}
		var out io.Reader = stdoutR
		if opts.inventory {
			br := bufio.NewReaderSize(stdoutR, 64<<10)
			inv, seen, ierr := readInventorySection(br)
			if ierr != nil {
				normErr = ierr
				return
			}
			if seen {
				inventory, in.FromSBOM = inv, true
			}
			out = br
		}
		r, nerr := normalise.Trivy{}.Normalise(out, in)
		if nerr != nil {
			normErr = nerr
			return
		}
		rep = &r
	}()

	allDone := make(chan struct{})
	go func() {
		<-demuxDone
		<-normDone
		close(allDone)
	}()
	// stop cuts the job short and waits for its goroutines.
	stop := func() {
		_ = conn.Close()
		cancelExport()
		_ = stdoutR.CloseWithError(errAborted)
		<-exportDone
		<-allDone
	}

	deadline := s.clk.After(j.eff.Budget + HardDeadlineGrace)
	select {
	case <-allDone:
	case <-deadline:
		// The Engine API cannot kill one exec, so the container goes (D-08). The
		// exec's exit is read before the container is removed (Pitfall 1).
		j.kill(func() { s.killScanner(ctx, containerID, execID) })
		stop()
		return finish(classify(classifyInput{deadline: true}), true)
	case <-ctx.Done():
		stop()
		// Closing the attach does not end the exec: once it has its input, the
		// scanner runs on. The job keeps its slot until the exec ends, so the next
		// job does not share a container limited for one (AG-03). An exec still
		// running at the hard deadline is ended as at a deadline.
		if !s.awaitExecEnd(execID, deadline, j.stopped) {
			j.kill(func() { s.killScanner(ctx, containerID, execID) })
			return finish(failure(scanwire.ErrScannerError, "the job was cancelled"), true)
		}
		return finish(failure(scanwire.ErrScannerError, "the job was cancelled"), false)
	}

	exit := s.waitExit(ctx, execID)
	start, trailer, tail := parseStderr(sink.bytes())
	oomNow := int64(-1)
	if exit == 137 && trailer == nil {
		// The wrapper itself was killed: ask the container's own cgroup whether the
		// OOM killer did it.
		oomNow = s.oomKills(ctx, containerID)
	}
	if rep != nil && trailer != nil {
		completeReport(rep, trailer, sent.Load(), s.clk.Now().Sub(started))
	}
	copyErr := fr.copyErr
	if demuxErr != nil {
		copyErr = errors.Join(copyErr, fmt.Errorf("read the scanner's output: %w", demuxErr))
	}
	out := finish(classify(classifyInput{
		exportErr: fr.exportErr,
		copyErr:   copyErr,
		exit:      exit,
		trailer:   trailer,
		start:     start,
		oomNow:    oomNow,
		normErr:   normErr,
		report:    rep,
		tail:      tail,
		rematch:   opts.rematch,
	}), false)
	out.Trailer = trailer
	if out.Result.Report != nil {
		out.Inventory = inventory
	}
	return out
}

// maxInventoryHeaderLine bounds the header line of the inventory section (T-32-17).
const maxInventoryHeaderLine = 1 << 10

// readInventorySection reads the wrapper's inventory section from the start of
// stdout when it has one: the header line, then exactly the declared number of gzip
// bytes whose SHA-256 must match (D-07). A stdout that does not start with the
// section's prefix (an older wrapper) has none, and nothing is consumed from it. A
// bad header, a short read or a hash mismatch is an error: the scan ends as
// scanner_error and no report is sent.
func readInventorySection(br *bufio.Reader) (inv []byte, seen bool, err error) {
	head, _ := br.Peek(len(scanwire.InventoryPrefix))
	if string(head) != scanwire.InventoryPrefix {
		return nil, false, nil
	}
	line := make([]byte, 0, 128)
	for {
		b, rerr := br.ReadByte()
		if rerr != nil {
			return nil, true, fmt.Errorf("the scanner's inventory header ends early: %w", rerr)
		}
		line = append(line, b)
		if b == '\n' {
			break
		}
		if len(line) > maxInventoryHeaderLine {
			return nil, true, errors.New("the scanner's inventory header line is longer than 1 KiB")
		}
	}
	h, perr := scanwire.ParseInventoryHeader(line)
	if perr != nil {
		return nil, true, fmt.Errorf("the scanner's inventory header is not valid: %w", perr)
	}
	inv = make([]byte, h.Size)
	if _, rerr := io.ReadFull(br, inv); rerr != nil {
		return nil, true, fmt.Errorf("the scanner's inventory ends before the %d bytes its header declares: %w", h.Size, rerr)
	}
	if sum := sha256.Sum256(inv); hex.EncodeToString(sum[:]) != h.SHA256 {
		return nil, true, errors.New("the scanner's inventory does not match the SHA-256 in its header")
	}
	return inv, true, nil
}

// completeReport adds what only the wrapper knows: the DB the scan used and the
// resources it took. The normaliser has already filled everything else.
func completeReport(rep *scanwire.Report, t *scanwire.Trailer, sent int64, elapsed time.Duration) {
	rep.DB.Schema = t.DBSchema
	if at, err := time.Parse(time.RFC3339, t.DBUpdatedAt); err == nil {
		rep.DB.UpdatedAt = at
	}
	received := t.Bytes
	if received == 0 {
		received = sent
	}
	rep.Stats = scanwire.Stats{
		BytesReceived:      received,
		PeakMemoryBytes:    t.PeakMemoryBytes,
		PeakAnonBytes:      t.PeakAnonBytes,
		ContainerPeakBytes: t.ContainerPeakBytes,
		OOMKillDelta:       t.OOMKillDelta,
	}
	rep.DurationMs = elapsed.Milliseconds()
}

// waitExit reads the exec's exit code once it has stopped running. A running exec
// reports exit 0, so the code is read only after Running is false, and the wait
// is bounded. It returns -1 when the code could not be read.
func (s *Service) waitExit(ctx context.Context, execID string) int {
	for range execPollMax {
		running, exit, err := s.eng.ExecInspect(ctx, execID)
		if err != nil {
			return -1
		}
		if !running {
			return exit
		}
		select {
		case <-s.clk.After(execPollInterval):
		case <-ctx.Done():
			return -1
		}
	}
	return -1
}

// awaitExecEnd waits, after a job was cancelled, for its exec to stop running. It
// polls every cancelPollInterval and returns true when the exec ended, when its
// state cannot be read, when the job was stopped on purpose (the container is
// going anyway) or when the agent is closing. It returns false when the hard
// deadline passed with the exec still running.
func (s *Service) awaitExecEnd(execID string, deadline <-chan time.Time, stopped <-chan struct{}) bool {
	for {
		select {
		case <-stopped:
			return true
		default:
		}
		ictx, cancel := context.WithTimeout(s.ctx, engineCallTimeout)
		running, _, err := s.eng.ExecInspect(ictx, execID)
		cancel()
		if err != nil || !running {
			return true
		}
		select {
		case <-s.clk.After(cancelPollInterval):
		case <-deadline:
			return false
		case <-stopped:
			return true
		case <-s.ctx.Done():
			return true
		}
	}
}

// killScanner is the agent's backstop at the hard deadline: kill the container,
// read the exec's exit while the exec record still exists, remove the container.
// The next job gets a fresh container.
func (s *Service) killScanner(ctx context.Context, containerID, execID string) {
	kctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), killTimeout)
	defer cancel()
	if err := s.eng.ContainerKill(kctx, containerID); err != nil && !errors.Is(err, ErrNotFound) {
		s.log.Warn("could not kill the scanner container", "error", err)
	}
	if running, exit, err := s.eng.ExecInspect(kctx, execID); err == nil {
		s.log.Info("the scanner container was killed at its deadline", "execRunning", running, "execExit", exit)
	}
	if err := s.eng.ContainerRemove(kctx, containerID, true); err != nil && !errors.Is(err, ErrNotFound) {
		s.log.Warn("could not remove the scanner container", "error", err)
	}
}

// capWriter keeps at most max bytes and fails after that.
type capWriter struct {
	buf []byte
	max int
}

var errCapped = errors.New("scan: output is longer than the limit")

func (c *capWriter) Write(p []byte) (int, error) {
	if len(c.buf)+len(p) > c.max {
		return 0, errCapped
	}
	c.buf = append(c.buf, p...)
	return len(p), nil
}

// oomKills reads the scanner container's oom_kill count with a short exec of the
// wrapper's stats command. It returns -1 when it cannot.
func (s *Service) oomKills(ctx context.Context, containerID string) int64 {
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), statsTimeout)
	defer cancel()
	id, err := s.eng.ExecCreate(sctx, containerID, []string{scannerBinary, "stats"}, nil)
	if err != nil {
		return -1
	}
	conn, err := s.eng.ExecAttach(sctx, id)
	if err != nil {
		return -1
	}
	defer func() { _ = conn.Close() }()
	// Reads on the hijacked connection do not follow the context.
	stopWatch := context.AfterFunc(sctx, func() { _ = conn.Close() })
	defer stopWatch()
	_ = conn.CloseWrite()

	out := &capWriter{max: maxStatsOutput}
	if _, err := stdcopy.StdCopy(out, io.Discard, conn); err != nil {
		return -1
	}
	if s.waitExit(sctx, id) != 0 {
		return -1
	}
	var rep struct {
		OOMKill *int64 `json:"oomKill"`
	}
	if json.Unmarshal(out.buf, &rep) != nil || rep.OOMKill == nil {
		return -1
	}
	return *rep.OOMKill
}
