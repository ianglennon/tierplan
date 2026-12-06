// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/moby/moby/api/pkg/stdcopy"

	"github.com/ianglennon/tierplan/proto/dbwire"
)

const (
	// dbFrameTimeout bounds the wait for the next frame of a DB transfer: a chunk
	// at the slowest paced rate (16 KiB/s) is 256 KiB, which is 16 s, so two minutes
	// leaves a wide margin before a silent server ends the stream.
	dbFrameTimeout = 2 * time.Minute
	// maxOfferBytes is the largest blob the agent accepts an offer for.
	maxOfferBytes = 2 << 30
	// maxWrapperLine is the most one wrapper result may print on stdout.
	maxWrapperLine = 64 << 10
	// dbExecTimeout bounds a db-status and the end of a db-receive: the wrapper has
	// the whole blob (or nothing to read) by then.
	dbExecTimeout = 2 * time.Minute
	// dbInstallTimeout bounds db-install: it hashes, unpacks and checks the blob.
	dbInstallTimeout = 30 * time.Minute
	// dbCancelWriteTimeout bounds the write of a db_cancel: the server may be gone.
	dbCancelWriteTimeout = 5 * time.Second
)

// dbCancelCause is the cause of a sync's context when the agent ends it on purpose
// (a scan_off or a stop), and the reason the server is told.
type dbCancelCause struct{ reason string }

func (c *dbCancelCause) Error() string { return "the DB sync was cancelled: " + c.reason }

// cancelReason is the reason the agent cancelled the sync's context with, if it did.
func cancelReason(ctx context.Context) (string, bool) {
	var c *dbCancelCause
	if errors.As(context.Cause(ctx), &c) {
		return c.reason, true
	}
	return "", false
}

// writeCancel tells the server the agent ended the sync (db_cancel with the reason)
// and says whether it did: it writes nothing when the context did not end for such
// a reason. The write is best effort, with a short deadline.
func writeCancel(ctx context.Context, st net.Conn, w io.Writer) bool {
	reason, ok := cancelReason(ctx)
	if !ok {
		return false
	}
	_ = st.SetWriteDeadline(time.Now().Add(dbCancelWriteTimeout))
	_ = dbwire.WriteFrame(w, dbwire.Cancel{T: dbwire.TypeCancel, Reason: reason})
	return true
}

// dbWant is a DB sync's request for the scanner container. The scheduler goroutine
// is the only caller of ensureContainer, so a sync hands its request to it (D-08).
type dbWant struct {
	// ctx is the sync's context: ending it aborts a slow ensure.
	ctx context.Context
	// reply gets exactly one answer, and has room for it, so the scheduler never
	// waits for a sync that went away.
	reply chan dbReply
}

// dbReply is the scheduler's answer to a dbWant.
type dbReply struct {
	id  string
	err error
}

// dbRefusedWarned limits the warning of RefuseDB to one per process.
var dbRefusedWarned atomic.Bool

// RefuseDB answers a DB stream of a session whose server was not verified with
// db_err insecure_session and nothing else: a spoofed server must not make the
// agent write to the scanner's volume or run its wrapper. It makes no Docker call.
func RefuseDB(st net.Conn, log *slog.Logger) {
	defer func() { _ = st.Close() }()
	_ = st.SetReadDeadline(time.Now().Add(readRequestTimeout))
	if _, err := dbwire.ReadFrame(st, dbwire.MaxControlFrameBytes); err != nil {
		return
	}
	w := &chunkedWriter{c: st}
	_ = dbwire.WriteFrame(w, dbwire.Err{T: dbwire.TypeErr, Code: dbwire.ErrInsecureSession, Detail: "the session to the server is not verified; a DB transfer needs a TLS-verified session"})
	if log != nil && dbRefusedWarned.CompareAndSwap(false, true) {
		log.Warn("the server offered the agent a vulnerability DB over a connection that was not verified; the agent refused. A DB transfer needs a TLS-verified session")
	}
}

// dbErr is the db_err frame with code, its detail cut to what a frame may carry.
func dbErr(code, detail string) dbwire.Err {
	return dbwire.Err{T: dbwire.TypeErr, Code: code, Detail: sentenceDetail(detail)}
}

// sentenceDetail cuts a detail to dbwire.MaxDetailLen on a rune boundary.
func sentenceDetail(s string) string {
	if len(s) <= dbwire.MaxDetailLen {
		return s
	}
	cut := dbwire.MaxDetailLen
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// ServeDB serves one DB stream (D-01): it reads the server's offer, answers with a
// have, receives the blob into one long-lived db-receive exec, has db-install check
// and swap it, and answers db_installed. The caller has verified the session; on one
// that is not verified it calls RefuseDB instead. Every refusal before the have is a
// db_err and makes no Docker call.
func (s *Service) ServeDB(ctx context.Context, st net.Conn) {
	defer func() { _ = st.Close() }()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	// Ending ctx ends a read that waits for the server. A cancel the agent chose
	// (scan_off, stop) only ends the read, so the db_cancel can still be written.
	defer context.AfterFunc(ctx, func() {
		if _, ours := cancelReason(ctx); ours {
			_ = st.SetReadDeadline(time.Now())
			return
		}
		_ = st.Close()
	})()
	// Closing the service ends a sync as stopped, wherever it waits.
	defer context.AfterFunc(s.ctx, func() { cancel(&dbCancelCause{reason: dbwire.CancelStopped}) })()
	w := &chunkedWriter{c: st}
	refuse := func(code, detail string) {
		_ = dbwire.WriteFrame(w, dbErr(code, detail))
	}

	_ = st.SetReadDeadline(time.Now().Add(readRequestTimeout))
	body, err := dbwire.ReadFrame(st, dbwire.MaxControlFrameBytes)
	_ = st.SetReadDeadline(time.Time{})
	if err != nil {
		if errors.Is(err, dbwire.ErrFrameTooLarge) || errors.Is(err, dbwire.ErrEmptyFrame) {
			refuse(dbwire.ErrProtocol, "the first frame is empty or longer than 64 KiB")
		}
		return
	}
	if typ, err := dbwire.Peek(body); err != nil || typ != dbwire.TypeOffer {
		refuse(dbwire.ErrProtocol, "the first frame of a DB stream must be a db_offer")
		return
	}
	var offer dbwire.Offer
	if err := json.Unmarshal(body, &offer); err != nil {
		refuse(dbwire.ErrInvalidOffer, "the offer is not valid JSON")
		return
	}
	if code, detail := s.beginDB(offer, cancel); code != "" {
		refuse(code, detail)
		return
	}
	defer s.endDB()

	cid, err := s.dbContainer(ctx)
	if err != nil {
		if writeCancel(ctx, st, w) {
			return
		}
		s.log.Warn("DB sync: the scanner container is not ready", "error", err)
		refuse(dbwire.ErrScannerUnavailable, sentenceDetail(err.Error()))
		return
	}

	status, err := s.runStatus(ctx, cid)
	if err != nil {
		if writeCancel(ctx, st, w) {
			return
		}
		s.log.Warn("DB sync: db-status failed", "error", err)
		refuse(dbwire.ErrScannerUnavailable, sentenceDetail("db-status: "+err.Error()))
		return
	}
	have := dbwire.Have{T: dbwire.TypeHave, V: dbwire.ProtoVersion}
	if status.DB == dbwire.DBPresent && status.Schema == offer.Schema && status.BuiltAt != nil {
		have.Schema, have.BuiltAt = status.Schema, status.BuiltAt
		// Builds are compared to the second, as the server does: a hello's time may be
		// cut to whole seconds.
		if !status.BuiltAt.Truncate(time.Second).Before(offer.BuiltAt.Truncate(time.Second)) {
			// The volume holds the offered build or a newer one: the server sees it in
			// the have and sends nothing.
			_ = dbwire.WriteFrame(w, have)
			return
		}
	}
	var offset int64
	for _, p := range status.Parts {
		if p.Digest == offer.Digest && p.Size > 0 && p.Size <= offer.Size {
			offset = p.Size
			have.Partial = &dbwire.Partial{Digest: p.Digest, Offset: p.Size}
			break
		}
	}
	// D-11: no byte travels when the volume cannot hold the sync.
	if need := dbwire.PreflightNeed(offer.Size-offset, status.UnpackedBytes); status.FreeBytes < need {
		refuse(dbwire.ErrNoSpace, fmt.Sprintf("need %d bytes, free %d", need, status.FreeBytes))
		return
	}
	if err := dbwire.WriteFrame(w, have); err != nil {
		return
	}

	complete, ok := s.receiveDB(ctx, st, w, cid, offer, offset)
	if !ok || !complete {
		return
	}
	// The swap waits until no scan job runs and holds the queued ones (D-10).
	if !s.awaitInstall(ctx) {
		writeCancel(ctx, st, w)
		return
	}
	defer s.endInstall()
	// The container may have been removed while the install waited (a job's deadline
	// kills it), so ask for it again; the part is on the volume either way.
	cid, err = s.dbContainer(ctx)
	if err != nil {
		if writeCancel(ctx, st, w) {
			return
		}
		s.log.Warn("DB sync: the scanner container is not ready for the install", "error", err)
		refuse(dbwire.ErrScannerUnavailable, sentenceDetail(err.Error()))
		return
	}
	// A scan_off or a stop that came while the install waited: nothing is installed.
	if ctx.Err() != nil {
		writeCancel(ctx, st, w)
		return
	}
	res, err := s.runInstall(ctx, cid, offer)
	if err != nil {
		if writeCancel(ctx, st, w) {
			return
		}
		s.log.Warn("DB sync: db-install failed", "error", err)
		_ = dbwire.WriteFrame(w, dbwire.Installed{T: dbwire.TypeInstalled, Error: dbwire.ErrInstallFailed, Detail: sentenceDetail(err.Error())})
		return
	}
	inst := dbwire.Installed{T: dbwire.TypeInstalled, Schema: res.Schema, BuiltAt: res.BuiltAt, Error: res.Error, Detail: sentenceDetail(res.Detail)}
	if inst.Error != "" && !dbwire.ValidCode(inst.Error) {
		inst.Error = dbwire.ErrInstallFailed
	}
	_ = dbwire.WriteFrame(w, inst)
	if inst.Error == "" {
		// The next hello reports the new build.
		s.refreshAsync()
	}
}

// beginDB checks an offer and takes the one DB sync slot. It returns the error code
// and detail of the refusal, or "" with the slot taken. Nothing here calls Docker.
func (s *Service) beginDB(offer dbwire.Offer, cancel context.CancelCauseFunc) (code, detail string) {
	if !s.cfg.On {
		d := "scanning is turned off on this host"
		if s.cfg.OffReason != "" {
			d += " (" + s.cfg.OffReason + ")"
		}
		return dbwire.ErrDisabledByHost, d
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.closed || s.off || s.stopping:
		return dbwire.ErrStopped, "scanning is off or the agent is stopping"
	case offer.Schema != s.pin.DBSchema:
		return dbwire.ErrWrongSchema, fmt.Sprintf("the scanner reads schema %d, the offer is schema %d", s.pin.DBSchema, offer.Schema)
	case !dbwire.ValidDigest(offer.Digest):
		return dbwire.ErrInvalidOffer, "digest: not sha256 and 64 lowercase hex digits"
	case offer.Size <= 0 || offer.Size > maxOfferBytes:
		return dbwire.ErrInvalidOffer, fmt.Sprintf("size: 1 to %d bytes", int64(maxOfferBytes))
	case offer.BuiltAt.IsZero():
		return dbwire.ErrInvalidOffer, "builtAt: the offer names no build time"
	case s.dbBusy:
		return dbwire.ErrBusy, "a DB sync already runs on this agent"
	}
	s.dbBusy = true
	// Off and Stop end the sync through this, under the same lock that gave them
	// the answer above, so a sync is never left running by one that came between.
	s.dbCancel = func(reason string) { cancel(&dbCancelCause{reason: reason}) }
	return "", ""
}

// endDB gives the DB sync slot back and wakes the scheduler, which starts the idle
// timer of the container if nothing else holds it.
func (s *Service) endDB() {
	s.mu.Lock()
	s.dbBusy = false
	s.dbCancel = nil
	s.signalLocked()
	s.mu.Unlock()
}

// awaitInstall asks the scheduler for the install slot and waits for the grant,
// which it gives once no job runs. From the request until endInstall no queued job
// starts. It returns false when ctx ended first; the slot is then not held.
func (s *Service) awaitInstall(ctx context.Context) bool {
	grant := make(chan struct{})
	s.mu.Lock()
	s.installWant = grant
	s.signalLocked()
	hook := s.onInstallWait
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	select {
	case <-grant:
		return true
	case <-ctx.Done():
		s.mu.Lock()
		if s.installWant == grant {
			s.installWant = nil
		} else {
			// The grant came as the context ended: give the slot back.
			s.installing = false
		}
		s.signalLocked()
		s.mu.Unlock()
		return false
	}
}

// endInstall gives the install slot back and lets the held jobs start.
func (s *Service) endInstall() {
	s.mu.Lock()
	s.installing = false
	s.signalLocked()
	s.mu.Unlock()
}

// grantInstall is the scheduler's half of awaitInstall: it grants a pending
// install once no job runs. Only the scheduler goroutine starts jobs, and
// dispatchOne starts none while installWant is pending or installing is set, so
// nothing starts between the check and the grant.
func (s *Service) grantInstall() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.installWant == nil || len(s.q.running) > 0 {
		return
	}
	s.installing = true
	close(s.installWant)
	s.installWant = nil
}

// dbContainer asks the scheduler for the scanner container, which it makes lazily as
// it does for a job, and waits for the answer.
func (s *Service) dbContainer(ctx context.Context) (string, error) {
	want := &dbWant{ctx: ctx, reply: make(chan dbReply, 1)}
	s.mu.Lock()
	s.dbWant = want
	s.signalLocked()
	s.mu.Unlock()
	select {
	case r := <-want.reply:
		return r.id, r.err
	case <-ctx.Done():
		s.mu.Lock()
		if s.dbWant == want {
			s.dbWant = nil
		}
		s.mu.Unlock()
		return "", ctx.Err()
	}
}

// serveDBWant is the scheduler's half of dbContainer. It runs on the scheduler
// goroutine, before the queue is looked at, so a sync starts the container the way a
// job does: under the life slot, with the limits of the container that is there, or
// else the host's defaults.
func (s *Service) serveDBWant() {
	s.mu.Lock()
	want := s.dbWant
	if want != nil && s.killing > 0 {
		// A job's deadline is killing and removing the container: a container made now
		// would race the dying one (AG-08). killDone wakes the scheduler again.
		s.mu.Unlock()
		return
	}
	s.dbWant = nil
	stopped := s.closed || s.stopping
	have, eff := s.haveContainer, s.contEff
	s.mu.Unlock()
	if want == nil {
		return
	}
	reply := func(id string, err error) { want.reply <- dbReply{id: id, err: err} }
	if stopped {
		reply("", errors.New("the agent is stopping"))
		return
	}
	if !s.acquireLife(want.ctx) {
		reply("", errors.New("the DB sync was cancelled"))
		return
	}
	defer s.releaseLife()
	if !have {
		host, err := s.limits(want.ctx)
		s.noteHost(err)
		if err != nil {
			reply("", err)
			return
		}
		eff = ForRequest(host, nil, 0)
	}
	id, err := s.prepareContainer(want.ctx, eff, false)
	reply(id, err)
}

// boundedBuffer keeps the first max bytes written to it and notes that more came.
type boundedBuffer struct {
	buf  bytes.Buffer
	max  int
	over bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.buf.Len(); room < len(p) {
		b.over = true
		p = p[:max(room, 0)]
	}
	b.buf.Write(p)
	return len(p), nil
}

// dbExec is one wrapper exec: its attached connection and the stdout that a
// goroutine demultiplexes from the moment it started, so a wrapper that logs on
// stderr never waits for the agent to read it.
type dbExec struct {
	id   string
	conn ExecConn
	out  *boundedBuffer
	done chan struct{}
}

// startDBExec runs the wrapper with args in the container and starts reading its
// output. The caller closes it with finish.
func (s *Service) startDBExec(ctx context.Context, containerID string, args ...string) (*dbExec, error) {
	cmd := append([]string{scannerBinary}, args...)
	id, err := s.eng.ExecCreate(ctx, containerID, cmd, []string{"HOME=" + scannerHome})
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", args[0], err)
	}
	conn, err := s.eng.ExecAttach(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("attach to %s: %w", args[0], err)
	}
	x := &dbExec{id: id, conn: conn, out: &boundedBuffer{max: maxWrapperLine}, done: make(chan struct{})}
	go func() {
		defer close(x.done)
		_, _ = stdcopy.StdCopy(x.out, io.Discard, conn)
		// The exec ended: nothing more can be written to it.
		_ = conn.Close()
	}()
	return x, nil
}

// finish ends the exec's input, waits for its output to end and for its exit code,
// and returns the first JSON line of its stdout. exit is -1 when it could not be
// read. The wait runs on a context of its own, so a stream that ended does not cut
// the wrapper's answer short.
func (s *Service) finishDBExec(ctx context.Context, x *dbExec, limit time.Duration, v any) (exit int, err error) {
	_ = x.conn.CloseWrite()
	// The limit runs on the service's clock, so a test fires it without waiting.
	deadline := s.clk.After(limit)
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), limit)
	defer cancel()
	select {
	case <-x.done:
	case <-deadline:
		_ = x.conn.Close()
		<-x.done
		return -1, errWrapperTimeout
	}
	exit = s.waitExit(wctx, x.id)
	if v == nil {
		return exit, nil
	}
	return exit, parseWrapperLine(x.out, v)
}

// errWrapperTimeout is a wrapper exec that did not finish within its limit.
var errWrapperTimeout = errors.New("the wrapper did not finish in time")

// killDBContainer kills the scanner container, which stops a db-install that outlived
// its limit, and removes it, so the next scan or sync makes a fresh one. The caller
// holds the install slot, so no job runs in the container meanwhile.
func (s *Service) killDBContainer(ctx context.Context, containerID, execID string) {
	s.killScanner(ctx, containerID, execID)
	s.mu.Lock()
	s.haveContainer = false
	s.mu.Unlock()
}

// parseWrapperLine decodes the one JSON line a wrapper subcommand prints. Anything
// else on stdout is a log and is skipped.
func parseWrapperLine(b *boundedBuffer, v any) error {
	if b.over {
		return fmt.Errorf("the wrapper printed more than %d bytes", maxWrapperLine)
	}
	for _, line := range bytes.Split(b.buf.Bytes(), []byte{'\n'}) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		if err := json.Unmarshal(line, v); err != nil {
			return fmt.Errorf("the wrapper's result is not valid: %w", err)
		}
		return nil
	}
	return errors.New("the wrapper printed no result")
}

// runStatus runs db-status: what the volume holds and how much room it has.
func (s *Service) runStatus(ctx context.Context, containerID string) (dbwire.Status, error) {
	var st dbwire.Status
	x, err := s.startDBExec(ctx, containerID, dbwire.CmdStatus)
	if err != nil {
		return st, err
	}
	exit, perr := s.finishDBExec(ctx, x, dbExecTimeout, &st)
	switch {
	case exit != 0:
		return dbwire.Status{}, fmt.Errorf("exit code %d", exit)
	case perr != nil:
		return dbwire.Status{}, perr
	case st.V != dbwire.WrapperVersion:
		return dbwire.Status{}, fmt.Errorf("the wrapper answered version %d, want %d", st.V, dbwire.WrapperVersion)
	}
	return st, nil
}

// receiveDB drives one db-receive exec from offset and reads the server's frames
// into it. complete is true when the whole blob is on the volume and the install may
// run. ok is false when the stream or the exec failed and the agent has answered (or
// cannot). A cut stream, a db_cancel and a db_err from the server close the exec's
// stdin and leave the .part where it is.
func (s *Service) receiveDB(ctx context.Context, st net.Conn, w io.Writer, cid string, offer dbwire.Offer, offset int64) (complete, ok bool) {
	x, err := s.startDBExec(ctx, cid, dbwire.CmdReceive,
		"--digest", offer.Digest,
		"--offset", strconv.FormatInt(offset, 10),
		"--size", strconv.FormatInt(offer.Size, 10))
	if err != nil {
		s.log.Warn("DB sync: could not start db-receive", "error", err)
		_ = dbwire.WriteFrame(w, dbErr(dbwire.ErrScannerUnavailable, sentenceDetail(err.Error())))
		return false, false
	}
	// A reply is owed when the stream failed for a reason the server must learn.
	var (
		reply      *dbwire.Err
		ended      bool
		stdinError error
	)
	received := offset
loop:
	for {
		_ = st.SetReadDeadline(time.Now().Add(dbFrameTimeout))
		// Checked after the deadline is set: a cancel that came before it is seen
		// here, one that comes later shortens the deadline.
		if ctx.Err() != nil {
			break
		}
		body, err := dbwire.ReadFrame(st, dbwire.MaxChunkFrameBytes)
		if err != nil {
			if errors.Is(err, dbwire.ErrFrameTooLarge) || errors.Is(err, dbwire.ErrEmptyFrame) {
				e := dbErr(dbwire.ErrProtocol, "a frame that is empty or larger than a chunk frame may be")
				reply = &e
			}
			// Otherwise a cut stream or a read timeout: keep the part.
			break
		}
		typ, err := dbwire.Peek(body)
		if err != nil {
			e := dbErr(dbwire.ErrProtocol, "an unknown frame on the DB stream")
			reply = &e
			break
		}
		switch typ {
		case dbwire.TypeChunk:
			off, data, err := dbwire.DecodeChunk(body)
			if err != nil {
				e := dbErr(dbwire.ErrProtocol, "a malformed chunk frame")
				reply = &e
				break loop
			}
			if off != received {
				e := dbErr(dbwire.ErrProtocol, fmt.Sprintf("a chunk at offset %d, expected %d", off, received))
				reply = &e
				break loop
			}
			if _, err := x.conn.Write(data); err != nil {
				stdinError = err
				break loop
			}
			received += int64(len(data))
		case dbwire.TypeEnd:
			var end dbwire.End
			if err := json.Unmarshal(body, &end); err != nil || end.Size != offer.Size {
				e := dbErr(dbwire.ErrProtocol, "db_end does not carry the offered size")
				reply = &e
				break loop
			}
			if received != offer.Size {
				e := dbErr(dbwire.ErrTruncated, fmt.Sprintf("db_end after %d of %d bytes", received, offer.Size))
				reply = &e
				break loop
			}
			ended = true
			break loop
		case dbwire.TypeCancel, dbwire.TypeErr:
			break loop
		default:
			e := dbErr(dbwire.ErrProtocol, "a "+typ+" frame is not expected after the have")
			reply = &e
			break loop
		}
	}
	_ = st.SetReadDeadline(time.Time{})

	var res dbwire.ReceiveResult
	exit, perr := s.finishDBExec(ctx, x, dbExecTimeout, &res)
	if reply != nil {
		_ = dbwire.WriteFrame(w, *reply)
		return false, false
	}
	if !ended {
		// The stream was cut or cancelled, or the exec stopped taking input: the
		// part stays for the next offer. The exec's input is closed by now.
		if writeCancel(ctx, st, w) {
			return false, false
		}
		if stdinError != nil {
			s.log.Warn("DB sync: db-receive stopped taking input", "error", stdinError, "result", res.Error)
			code, detail := dbwire.ErrInstallFailed, "db-receive stopped taking input"
			if perr == nil && res.Error != "" {
				code, detail = res.Error, res.Detail
			}
			if !dbwire.ValidCode(code) {
				code = dbwire.ErrInstallFailed
			}
			_ = dbwire.WriteFrame(w, dbErr(code, sentenceDetail(detail)))
		}
		return false, false
	}
	switch {
	case perr == nil && res.Error != "":
		// The wrapper's own refusal (no_space, invalid_offer), whatever its exit code.
		code := res.Error
		if !dbwire.ValidCode(code) {
			code = dbwire.ErrInstallFailed
		}
		_ = dbwire.WriteFrame(w, dbErr(code, res.Detail))
		return false, false
	case perr != nil || exit != 0:
		detail := fmt.Sprintf("db-receive exit code %d", exit)
		if perr != nil {
			detail += ": " + perr.Error()
		}
		_ = dbwire.WriteFrame(w, dbErr(dbwire.ErrInstallFailed, detail))
		return false, false
	case res.Size != offer.Size:
		_ = dbwire.WriteFrame(w, dbErr(dbwire.ErrTruncated, fmt.Sprintf("the part holds %d of %d bytes", res.Size, offer.Size)))
		return false, false
	}
	return true, true
}

// runInstall runs db-install over the part that arrived whole: the D-09 checks and
// the swap are the wrapper's. A non-zero exit with no result is install_failed.
func (s *Service) runInstall(ctx context.Context, cid string, offer dbwire.Offer) (dbwire.InstallResult, error) {
	var res dbwire.InstallResult
	x, err := s.startDBExec(ctx, cid, dbwire.CmdInstall,
		"--digest", offer.Digest,
		"--size", strconv.FormatInt(offer.Size, 10),
		"--schema", strconv.Itoa(offer.Schema))
	if err != nil {
		return res, err
	}
	exit, perr := s.finishDBExec(ctx, x, dbInstallTimeout, &res)
	if errors.Is(perr, errWrapperTimeout) {
		// Closing the exec's connection does not stop the wrapper, which could still
		// reach its renames once the install slot is released and scans start. Kill
		// the container and remove it first; RecoverSwap at the next start resolves
		// a swap that was cut half way.
		s.killDBContainer(ctx, cid, x.id)
	}
	switch {
	case perr != nil && exit != 0:
		return dbwire.InstallResult{}, fmt.Errorf("db-install exit code %d: %w", exit, perr)
	case perr != nil:
		return dbwire.InstallResult{}, perr
	case res.V != dbwire.WrapperVersion:
		return dbwire.InstallResult{}, fmt.Errorf("the wrapper answered version %d, want %d", res.V, dbwire.WrapperVersion)
	case res.Error == "" && exit != 0:
		return dbwire.InstallResult{}, fmt.Errorf("db-install exit code %d", exit)
	}
	return res, nil
}
