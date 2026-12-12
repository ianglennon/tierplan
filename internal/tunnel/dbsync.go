// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package tunnel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/ianglennon/tierplan/proto/dbwire"
	"github.com/ianglennon/tierplan/proto/wire"
)

// The server's half of the vulnerability DB transfer (phase 31): at hello the hub
// offers the mirror's DB to an agent whose scan setting is on and whose scanner
// reads a schema the mirror has, streams the blob from the agent's offset on a
// stream of kind wire.StreamKindDB, and records what the agent installed in a
// per-session view. The queue, the server-wide cap, the retries and the promotion
// fan-out are built on this in plan 31-14.

const (
	// DBSyncTimeout bounds one transfer in all, the wait for the install included:
	// a 143 MiB DB on the slowest link the SC6 spike measured took 44 minutes.
	DBSyncTimeout = 2 * time.Hour
	// DBInstallWait is how long the server waits for the agent's db_installed after
	// the last byte: the agent verifies, unpacks and installs, and waits for a
	// running scan first (D-10).
	DBInstallWait = time.Hour
	// dbFrameWait is how long the server waits for the agent's answer to the offer
	// and how long one write may take.
	dbFrameWait = 60 * time.Second
	// dbReaderGrace is how long the server waits, after a write failed, for what
	// the agent said before it closed the stream.
	dbReaderGrace = 5 * time.Second

	// DefaultDBCeiling is the sender's ceiling in bytes a second when the settings
	// give none (D-04).
	DefaultDBCeiling int64 = 4 << 20
	// DefaultDBConcurrency is how many agents the sender serves at once when the
	// settings give none. The queue reads it.
	DefaultDBConcurrency = 2
	// DefaultDBMinBehind is how far behind an agent that holds a DB must be before the
	// hub offers it a newer build. The maintainer chose no gate (plan 31-01, D-12), so
	// every agent behind by a second or more is offered each promoted build.
	DefaultDBMinBehind time.Duration = 0
)

const (
	// DBBusyRearm is how long the hub waits to offer again when the agent answers busy
	// right after the hub cancelled a transfer: the agent has not finished tearing the
	// cancelled one down, so nothing failed (B-WR-02).
	DBBusyRearm = 3 * time.Second
	// maxBusyRearms is how many busy answers in a row after a supersede are waited out
	// like that. A busy that outlasts them is an ordinary failure with its backoff.
	maxBusyRearms = 5
)

// What the DB view of an agent says about its sync. The empty string means nothing
// was ever decided for this agent in this session.
const (
	DBStateCurrent  = "current"
	DBStateQueued   = "queued"
	DBStateSyncing  = "syncing"
	DBStateFailed   = "failed"
	DBStateRetrying = "retrying"
)

// DBBuild is one build of the DB the mirror holds for a schema.
type DBBuild struct {
	Schema int
	// Digest is the OCI layer digest "sha256:<64 hex>" of the compressed blob.
	Digest  string
	Size    int64
	BuiltAt time.Time
}

// DBBlob is a mirror's blob open for reading. ReadAt must be safe to call from
// one goroutine at a time at any offset; Size is the length of the blob.
type DBBlob interface {
	io.ReaderAt
	io.Closer
	Size() int64
}

// DBSource is where the hub reads the mirror's DB builds. Plan 31-11 supplies the
// real one. Latest and NoteSchema are called from the goroutine that reads one
// agent's control stream, so they must return at once.
type DBSource interface {
	// Latest is the newest build the mirror holds for schema.
	Latest(schema int) (DBBuild, bool)
	// Open opens the blob of the build with this digest, which Latest named.
	Open(schema int, digest string) (DBBlob, error)
	// NoteSchema tells the source that an agent reported it reads schema, so the
	// mirror fetches that schema too (D-16). It must return at once.
	NoteSchema(schema int)
	// Refused tells the source that an agent could not install the build with this
	// digest and why: code is always a dbwire code (D-15). It is called once for each
	// error an agent reports when it installs, and must return at once.
	Refused(schema int, digest, code string)
}

// DBSyncSettings is what the sender may spend, read each time it is needed so a
// change takes effect on the next transfer.
type DBSyncSettings struct {
	// Ceiling is the most bytes a second one transfer sends (D-04).
	Ceiling int64
	// Concurrency is how many agents are served at once.
	Concurrency int
	// MinBehind is how far behind an agent's build must be before the hub offers a
	// newer one. Zero offers every newer build (D-12 as the maintainer kept it); an
	// agent with no DB is offered one whatever it is.
	MinBehind time.Duration
}

// WithDBSource sets where the hub reads the mirror's DB builds. A nil source keeps
// the default: no source, so nothing is ever offered. Call it before the hub
// serves.
func (h *Hub) WithDBSource(src DBSource) *Hub {
	h.db = src
	return h
}

// WithDBSettings sets where the hub reads the sender's settings. A nil function
// keeps the default (a 4 MiB/s ceiling, two agents at once, no lag gate). Call it
// before the hub serves.
func (h *Hub) WithDBSettings(f func() DBSyncSettings) *Hub {
	h.dbSettings = f
	return h
}

// dbSettingsNow is the settings in force, with a default for every field the
// source left at zero.
func (h *Hub) dbSettingsNow() DBSyncSettings {
	var st DBSyncSettings
	if h.dbSettings != nil {
		st = h.dbSettings()
	}
	if st.Ceiling <= 0 {
		st.Ceiling = DefaultDBCeiling
	}
	if st.Concurrency <= 0 {
		st.Concurrency = DefaultDBConcurrency
	}
	if st.MinBehind < 0 {
		st.MinBehind = DefaultDBMinBehind
	}
	return st
}

// dbView is what the hub knows about the DB of one agent, for the life of its
// session.
type dbView struct {
	// DB is wire.ScanDBPresent, ScanDBAbsent or ScanDBUnknown as the agent reported.
	DB string
	// Schema is the schema the agent's scanner reads (DBSyncSchema).
	Schema int
	// BuiltAt is the build the agent holds, zero when it holds none of Schema.
	BuiltAt time.Time
	State   string
	// Bytes and Total are the progress of a running transfer.
	Bytes, Total int64
	Digest       string
	// ErrorCode is a dbwire code: every code a view holds passes dbwire.ValidCode.
	ErrorCode string
	RetryAt   time.Time

	// failures is how many failed transfers in a row this session has had, which sets
	// the next wait (dbBackoff), and mismatch the digest an agent has already reported
	// a digest_mismatch for. Neither is shown, and both die with the session (D-07).
	failures int
	mismatch string
	// afterSupersede is true from a transfer the hub cancelled because a newer build
	// was promoted until the next one ends in anything but a busy answer, and rearms
	// is how many busy answers that stretch has had. The agent may still be tearing
	// down the cancelled transfer when the next offer arrives (B-WR-02).
	afterSupersede bool
	rearms         int
}

// seedDBView is the view of a session from the scan facts of its hello, which
// cleanScanFacts has already made safe. BuiltAt is the agent's only when the DB it
// holds is of the schema it reads.
func seedDBView(f *wire.ScanFacts) dbView {
	if f == nil {
		return dbView{}
	}
	v := dbView{DB: f.DB, Schema: f.DBSyncSchema}
	if f.DB == wire.ScanDBPresent && f.DBSyncSchema > 0 && f.DBSchema == f.DBSyncSchema {
		if t, err := time.Parse(time.RFC3339, f.DBUpdatedAt); err == nil {
			v.BuiltAt = t
		}
	}
	return v
}

// AgentDB is the DB view of one live agent, for the API.
type AgentDB struct {
	AgentID, EnvID, NodeID, Hostname string
	DB                               string
	Schema                           int
	BuiltAt                          time.Time
	State                            string
	Bytes, Total                     int64
	ErrorCode                        string
	RetryAt                          time.Time
}

func (s *Session) dbSnapshot() dbView {
	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	return s.dbv
}

// agentDB is the view of s as the API reads it.
func (s *Session) agentDB() AgentDB {
	v := s.dbSnapshot()
	a := AgentDB{
		AgentID: s.AgentID, EnvID: s.EnvID, Hostname: clip(s.Facts.Hostname, maxAuditNode),
		DB: v.DB, Schema: v.Schema, BuiltAt: v.BuiltAt, State: v.State, Bytes: v.Bytes, Total: v.Total,
		ErrorCode: v.ErrorCode, RetryAt: v.RetryAt,
	}
	if s.Facts.Swarm != nil {
		a.NodeID = clip(s.Facts.Swarm.NodeID, maxAuditNode)
	}
	return a
}

// setDB changes the view and wakes the waiters.
func (s *Session) setDB(f func(*dbView)) {
	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	s.setDBLocked(f)
}

// setDBLocked is setDB for a caller that holds dbMu.
func (s *Session) setDBLocked(f func(*dbView)) {
	f(&s.dbv)
	if s.dbWake != nil {
		close(s.dbWake)
		s.dbWake = nil
	}
}

// AwaitDB waits until cond holds for the session's DB view, which it checks now
// and after each change. It returns the view that satisfied it; ErrSessionEnded
// when the session ended first, or the context's error.
func (s *Session) AwaitDB(ctx context.Context, cond func(AgentDB) bool) (AgentDB, error) {
	for {
		// Take the channel in the same critical section as the read, so a change
		// between the read and the wait is not missed.
		s.dbMu.Lock()
		if s.dbWake == nil {
			s.dbWake = make(chan struct{})
		}
		ch := s.dbWake
		s.dbMu.Unlock()
		a := s.agentDB()
		if cond(a) {
			return a, nil
		}
		select {
		case <-ch:
		case <-s.done:
			if a = s.agentDB(); cond(a) {
				return a, nil
			}
			return a, ErrSessionEnded
		case <-ctx.Done():
			return a, ctx.Err()
		}
	}
}

// DBViews returns the DB view of every live agent of envID, ordered by node ID and
// then agent ID so a list of them does not move between requests.
func (h *Hub) DBViews(envID string) []AgentDB {
	h.mu.Lock()
	var live []*Session
	for _, s := range h.sessions {
		if s.EnvID == envID {
			live = append(live, s)
		}
	}
	h.mu.Unlock()
	out := make([]AgentDB, 0, len(live))
	for _, s := range live {
		out = append(out, s.agentDB())
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].NodeID != out[j].NodeID {
			return out[i].NodeID < out[j].NodeID
		}
		return out[i].AgentID < out[j].AgentID
	})
	return out
}

// offerDB is the hello half of the DB transfer (D-01, D-12, D-16). It returns at
// once in every case, as the control stream's goroutine needs: the transfer itself
// runs on its own goroutine under a bounded context.
//
// It tells the source which schema the agent reads, whatever the setting says. It
// offers only when the environment's scan setting is on, the agent reported a
// DBSyncSchema, and the mirror's build for exactly that schema is newer than the
// one the agent holds. The builds are compared here, before any stream is opened
// (Pitfall 7), so an agent that is current costs nothing.
func (h *Hub) offerDB(s *Session) {
	if h.db == nil {
		return
	}
	schema, ok := dbSchemaOf(s)
	if !ok {
		return
	}
	h.db.NoteSchema(schema)
	// A transfer in flight, or waiting for a place, sends the newest build when its turn comes: a second sync would
	// only fail on the busy slot. Each item waiting for the first DB offers it once the DB lands.
	if s.dbBusy() {
		return
	}
	if _, ok := h.currentBuild(s); !ok {
		return
	}
	go h.syncSession(s)
}

// OfferDB offers the live session of agentID the mirror's DB now, as a hello does,
// and under the same eligibility: only when the environment's scan setting is on,
// the agent reported the schema it reads, and the mirror's build for that schema is
// newer than the one the agent holds. It returns false when the agent has no live
// session, and true when it has one, whether or not an offer was started: the
// transfer itself runs on its own goroutine, so it returns at once. Callers: the scan
// service (plan 32-14), when a rematch waits on an agent that needs a DB.
func (h *Hub) OfferDB(agentID string) bool {
	s := h.Session(agentID)
	if s == nil || s.isGone() {
		return false
	}
	h.offerDB(s)
	return true
}

// maxSyncRounds bounds how many transfers one run of syncSession makes in a row: a
// digest_mismatch retry and a build promoted while a transfer ran are each one more.
const maxSyncRounds = 8

// syncSession is one agent's turn in the queue: it runs on its own goroutine, ends
// with the session, and gives up its places when each transfer is over.
func (h *Hub) syncSession(s *Session) {
	ctx, cancel := s.lifeCtx()
	defer cancel()
	for range maxSyncRounds {
		res, err := h.syncOnce(ctx, s)
		if err != nil {
			h.log.Warn("could not send the vulnerability DB to an agent", "agent_id", s.AgentID, "environment_id", s.EnvID, "error", err)
		}
		again := h.settleDB(s, res)
		if res.end == dbEndCurrent && !again {
			// A newer build may have been promoted while this one was sent.
			_, again = h.currentBuild(s)
		}
		if !again || ctx.Err() != nil {
			return
		}
	}
}

// settleDB acts on how a transfer ended: it resets the count of failures after a
// success, tells the source what an agent refused to install, and arms the wait before
// the next try after a failure. It reports true when the next try is to run at once.
func (h *Hub) settleDB(s *Session, r dbResult) (again bool) {
	if r.end == dbEndSuperseded {
		// The newer build is offered now: the agent has its slot, and the random delay
		// of a promotion was for agents that were idle.
		s.setDB(func(v *dbView) { v.afterSupersede, v.rearms = true, 0 })
		return true
	}
	// A busy answer to the offer that follows a supersede is the agent still tearing
	// the cancelled transfer down. It is no failure: offer again in a few seconds,
	// without counting it or stepping the backoff.
	if r.end == dbEndFailed && r.code == dbwire.ErrBusy && !r.installed && !s.isGone() {
		var rearm bool
		s.setDB(func(v *dbView) {
			if rearm = v.afterSupersede && v.rearms < maxBusyRearms; rearm {
				v.rearms++
				v.State, v.ErrorCode = DBStateQueued, ""
			}
		})
		if rearm {
			h.armDBOffer(s, DBBusyRearm, DBStateQueued)
			return false
		}
	}
	s.setDB(func(v *dbView) { v.afterSupersede, v.rearms = false, 0 })
	switch r.end {
	case dbEndCurrent:
		s.setDB(func(v *dbView) { v.failures, v.mismatch = 0, "" })
	case dbEndFailed:
		if r.installed {
			h.db.Refused(r.schema, r.digest, r.code)
		}
		if s.isGone() {
			return false
		}
		// A digest that does not match is retried once at once, from zero: the blob may
		// have been damaged on the way. A second mismatch of the same build is a failed
		// sync like any other.
		if r.installed && r.code == dbwire.ErrDigestMismatch {
			first := false
			s.setDB(func(v *dbView) {
				if v.mismatch != r.digest {
					v.mismatch, first = r.digest, true
				}
			})
			if first {
				return true
			}
		}
		var n int
		s.setDB(func(v *dbView) { n, v.failures = v.failures, min(v.failures+1, maxBackoffSteps) })
		h.armDBOffer(s, dbBackoff(n), DBStateRetrying)
	}
	return false
}

// worthOffering reports whether build is a build the hub would send to s: of the
// schema the agent reported, well formed, and newer than the agent's by at least
// the settings' MinBehind.
func (h *Hub) worthOffering(s *Session, schema int, b DBBuild) bool {
	if b.Schema != schema || !dbwire.ValidDigest(b.Digest) || b.Size <= 0 || b.BuiltAt.IsZero() {
		h.log.Warn("the DB source offered a build that is not valid for the schema an agent reads", "agent_id", s.AgentID, "schema", schema, "build_schema", b.Schema)
		return false
	}
	have := s.dbSnapshot().BuiltAt
	if have.IsZero() {
		return true
	}
	behind := sinceBuild(b.BuiltAt, have)
	return behind > 0 && behind >= h.dbSettingsNow().MinBehind
}

// sinceBuild is how far build a is after build b, to the second. A hello may carry a
// build time cut to whole seconds while the mirror's has a fraction, and an agent that
// holds the build must not read as behind it by that fraction.
func sinceBuild(a, b time.Time) time.Duration {
	return a.Truncate(time.Second).Sub(b.Truncate(time.Second))
}

// dbFrame is one frame the agent sent, or the error that ended its reading.
type dbFrame struct {
	typ  string
	body []byte
	err  error
}

// readDBFrames delivers each frame of st to out until a read fails, an unknown
// frame arrives or quit closes. The server reads on its own goroutine while it
// writes, because the stream is full duplex and the agent may cancel at any point.
// onFrame is called for each frame, and for the error that ends the reading, before it
// is delivered.
func readDBFrames(st io.Reader, out chan<- dbFrame, quit <-chan struct{}, onFrame func()) {
	for {
		var f dbFrame
		body, err := dbwire.ReadFrame(st, dbwire.MaxControlFrameBytes)
		if err == nil {
			f.body = body
			f.typ, err = dbwire.Peek(body)
		}
		f.err = err
		// Say so before waiting to be taken: the transfer may be blocked in a write.
		onFrame()
		select {
		case out <- f:
		case <-quit:
			return
		}
		if err != nil {
			return
		}
	}
}

// dbReadCode is the code a frame error is recorded as: a frame the contract does
// not allow is a protocol error, and anything else is a stream that was cut.
func dbReadCode(err error) string {
	switch {
	case errors.Is(err, dbwire.ErrFrameTooLarge), errors.Is(err, dbwire.ErrEmptyFrame), errors.Is(err, dbwire.ErrUnknownFrame):
		return dbwire.ErrProtocol
	}
	return dbwire.ErrTruncated
}

// errDBWait is why a wait for the agent's frame ended: it said nothing in time.
var errDBWait = errors.New("the agent sent nothing in time")

// errAgentSpoke is why a write was not started: the agent has a frame waiting.
var errAgentSpoke = errors.New("the agent sent a frame while the server was writing")

// errNewerBuild is why a wait ended: a newer build was promoted.
var errNewerBuild = errors.New("a newer build was promoted")

// How a transfer ended. The zero value is a transfer that sent nothing, because the
// agent was busy, gone or already served.
type dbEnd int

const (
	// dbEndCurrent: the agent holds the build, installed now or before.
	dbEndCurrent dbEnd = iota + 1
	// dbEndCancelled: the agent stopped, keeps its .part file and did not fail.
	dbEndCancelled
	// dbEndFailed: the transfer failed, with code.
	dbEndFailed
	// dbEndSuperseded: the hub cancelled the transfer because a newer build was promoted.
	dbEndSuperseded
)

// dbResult is what settleDB needs to know of a transfer.
type dbResult struct {
	end    dbEnd
	code   string
	schema int
	digest string
	// installed is true when the failure is an error the agent reported when it
	// installed the DB (a db_installed frame), which the mirror is told of (D-15).
	installed bool
}

// dbTransfer is one run of syncOnce.
type dbTransfer struct {
	h     *Hub
	s     *Session
	st    *yamux.Stream
	ctx   context.Context
	offer dbwire.Offer
	in    chan dbFrame
	// spoke counts the frames the agent has sent that the transfer has not yet taken
	// from in. A write is refused while there is one: the agent has something to say,
	// and a write that blocks on a window it no longer opens would hide it.
	spoke atomic.Int32
	res   dbResult
	// super is closed when a newer build is promoted while this transfer runs.
	super <-chan struct{}
	// releasePlace gives back the transfer's place in the whole server; it may be
	// called more than once.
	releasePlace func()
}

// syncOnce runs one transfer to s: it takes the session's one DB slot and a place in
// the whole server, then sends the offer, reads the agent's answer, streams the
// chunks from its offset, ends the blob and reads the agent's report. It records the
// outcome in the session's view and returns what went wrong, if anything. At most
// one runs per agent and at most DBSyncSettings.Concurrency in the server. life ends
// with the session.
func (h *Hub) syncOnce(life context.Context, s *Session) (dbResult, error) {
	if !s.acquireDB() {
		return dbResult{}, fmt.Errorf("agent %s: %w (a DB transfer is in flight)", s.AgentID, ErrBusy)
	}
	defer s.releaseDB()
	// A place in the whole server comes before the stream: no more transfers run at
	// once than the settings allow (D-05). The wait is bounded by the session alone;
	// the transfer's own bound starts when its turn does.
	if err := h.acquireDBServer(life, func() {
		s.setDB(func(v *dbView) {
			if v.State == "" || v.State == DBStateCurrent {
				v.State = DBStateQueued
			}
		})
	}); err != nil {
		return dbResult{}, fmt.Errorf("agent %s: wait for a place to send the DB: %w", s.AgentID, err)
	}
	// The place in the server is for the bytes on the link (D-05), so it is given back
	// once the last of them is sent, not when the agent has installed: the install wait
	// can take an hour and uses no bandwidth (B-WR-06). Whatever ends the transfer
	// earlier gives it back too, and only once.
	var placeOnce sync.Once
	releasePlace := func() { placeOnce.Do(h.releaseDBServer) }
	defer releasePlace()
	// The wait may have been long: what the mirror holds now, and whether the agent
	// still wants it, decide what is sent. The run is registered before the mirror is
	// asked, so a build promoted in between is seen by one or the other.
	var run *dbRun
	var b DBBuild
	for {
		run = s.beginDBRun()
		nb, ok := h.currentBuild(s)
		if !ok {
			s.endDBRun(run)
			s.clearQueued()
			return dbResult{}, nil
		}
		if s.setDBRunBuild(run, nb.BuiltAt) {
			b = nb
			break
		}
	}
	defer s.endDBRun(run)
	ctx, cancel := context.WithTimeout(life, DBSyncTimeout)
	defer cancel()
	if s.isGone() {
		return dbResult{}, fmt.Errorf("open a stream to agent %s: %w", s.AgentID, ErrAgentGone)
	}
	ys, err := s.ym.OpenStream()
	if err != nil {
		return dbResult{}, StreamTransport{s: s}.wrap(err)
	}
	// A cancelled context ends a read or a write at once instead of at its deadline.
	stop := context.AfterFunc(ctx, func() { _ = ys.SetDeadline(time.Unix(1, 0)) })
	quit := make(chan struct{})
	defer func() {
		close(quit)
		stop()
		_ = ys.Close()
	}()
	t := &dbTransfer{
		h: h, s: s, st: ys, ctx: ctx, in: make(chan dbFrame), super: run.super, releasePlace: releasePlace,
		offer: dbwire.Offer{T: dbwire.TypeOffer, V: dbwire.ProtoVersion, Schema: b.Schema, Digest: b.Digest, Size: b.Size, BuiltAt: b.BuiltAt},
	}
	err = t.run(quit)
	return t.res, err
}

// clearQueued takes back the queued or retrying state of a session that has nothing
// to be sent after all.
func (s *Session) clearQueued() {
	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	if s.dbq.stop != nil {
		return
	}
	s.setDBLocked(func(v *dbView) {
		if v.State == DBStateQueued || v.State == DBStateRetrying {
			v.State, v.RetryAt = "", time.Time{}
		}
	})
}

// armWrite gives the next write its deadline. The deadline just set may have
// overwritten the one a cancel put in the past, so the context is looked at after
// it is set, not before.
func (t *dbTransfer) armWrite() error {
	_ = t.st.SetWriteDeadline(time.Now().Add(dbFrameWait))
	if err := t.ctx.Err(); err != nil {
		return err
	}
	if t.spoke.Load() > 0 {
		return errAgentSpoke
	}
	return nil
}

// agentSpoke is called by the reading goroutine when the agent has sent a frame, or
// its end of the stream has closed, and the transfer has not taken it yet. It wakes a
// write that is blocked on a window the agent no longer opens, so the transfer reads
// what the agent said at once instead of when the write times out.
func (t *dbTransfer) agentSpoke() {
	t.spoke.Add(1)
	_ = t.st.SetWriteDeadline(time.Unix(1, 0))
}

// writeFailed handles a write that could not be started or did not finish: the
// context's end is a failure of its own, and anything else may be the agent speaking.
func (t *dbTransfer) writeFailed(what string, err error) error {
	if t.ctx.Err() != nil {
		return t.failIO(what, err)
	}
	return t.afterWriteError(what, err)
}

// recv waits for the next frame of the agent for at most wait. A watch that is not nil
// ends the wait with errNewerBuild when it closes.
func (t *dbTransfer) recv(wait time.Duration, watch <-chan struct{}) (dbFrame, error) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case f := <-t.in:
		t.spoke.Add(-1)
		return f, nil
	case <-watch:
		return dbFrame{}, errNewerBuild
	case <-timer.C:
		return dbFrame{}, errDBWait
	case <-t.ctx.Done():
		return dbFrame{}, t.ctx.Err()
	}
}

// fail records a failed transfer with a code the API may show, and returns the
// error for the log. The view never holds free text from the transport or the
// agent: a code outside the set is an install_failed, as dbwire.ValidCode says a
// receiver maps it. The hub's own framing verdicts pass valid constants and keep
// theirs.
func (t *dbTransfer) fail(code string, cause error) error {
	if !dbwire.ValidCode(code) {
		code = dbwire.ErrInstallFailed
	}
	t.s.setDB(func(v *dbView) {
		v.State, v.ErrorCode, v.RetryAt = DBStateFailed, code, time.Time{}
	})
	t.res = dbResult{end: dbEndFailed, code: code, schema: t.offer.Schema, digest: t.offer.Digest}
	return fmt.Errorf("agent %s: the DB transfer failed (%s): %w", t.s.AgentID, code, cause)
}

// failIO records a transfer that ended on a read or write error, a timeout or a
// cancelled context. The transport error goes to the log only, worded as a scan
// stream's read error is.
func (t *dbTransfer) failIO(what string, err error) error {
	code := dbReadCode(err)
	if cerr := t.ctx.Err(); cerr != nil {
		err = cerr
	}
	return t.fail(code, fmt.Errorf("%s: %w", what, t.s.mark(err)))
}

// supersede ends the transfer because a newer build was promoted: the agent is told
// and keeps its .part file, and nothing failed. The next round offers the newer build.
func (t *dbTransfer) supersede() error {
	if t.armWrite() == nil {
		_ = dbwire.WriteFrame(t.st, dbwire.Cancel{T: dbwire.TypeCancel, Reason: dbwire.CancelSuperseded})
	}
	t.s.setDB(func(v *dbView) { v.State, v.ErrorCode, v.RetryAt = DBStateQueued, "", time.Time{} })
	t.res.end = dbEndSuperseded
	return nil
}

// reportAgent tells the agent why the server ends the transfer, best effort.
func (t *dbTransfer) reportAgent(code string) {
	if t.armWrite() == nil {
		_ = dbwire.WriteFrame(t.st, dbwire.Err{T: dbwire.TypeErr, Code: code})
	}
}

// agentFrame records what a frame of the agent that ends the transfer says. A
// frame that does not belong there ends it as a protocol error.
func (t *dbTransfer) agentFrame(f dbFrame) error {
	if f.err != nil {
		return t.failIO("read the agent's frame", f.err)
	}
	switch f.typ {
	case dbwire.TypeCancel:
		// The agent stopped and keeps its .part file: nothing failed.
		t.s.setDB(func(v *dbView) { v.State, v.ErrorCode, v.RetryAt = "", "", time.Time{} })
		t.res.end = dbEndCancelled
		return nil
	case dbwire.TypeErr:
		var e dbwire.Err
		if json.Unmarshal(f.body, &e) != nil {
			return t.fail(dbwire.ErrProtocol, errors.New("a db_err frame that is not valid"))
		}
		return t.fail(e.Code, fmt.Errorf("the agent refused the DB with %q", clip(e.Code, 64)))
	}
	return t.fail(dbwire.ErrProtocol, fmt.Errorf("the agent sent a %q frame where none belongs", f.typ))
}

// run is the transfer. It returns nil when the agent ended it in a way that is not
// a failure (current, cancelled, installed).
func (t *dbTransfer) run(quit <-chan struct{}) error {
	if err := t.armWrite(); err != nil {
		return t.failIO("write the offer", err)
	}
	if _, err := t.st.Write([]byte{wire.StreamKindDB}); err != nil {
		return t.failIO("write the offer", err)
	}
	if err := dbwire.WriteFrame(t.st, t.offer); err != nil {
		return t.failIO("write the offer", err)
	}
	go readDBFrames(t.st, t.in, quit, t.agentSpoke)

	f, err := t.recv(dbFrameWait, t.super)
	if errors.Is(err, errNewerBuild) {
		return t.supersede()
	}
	if err != nil {
		return t.failIO("wait for the agent's answer to the offer", err)
	}
	if f.err != nil || f.typ != dbwire.TypeHave {
		return t.agentFrame(f)
	}
	var have dbwire.Have
	if err := json.Unmarshal(f.body, &have); err != nil {
		return t.fail(dbwire.ErrProtocol, errors.New("a db_have frame that is not valid"))
	}
	// Idempotency: an agent that holds the offered build, or a newer one, is sent
	// nothing and the stream ends with nothing more written.
	if have.BuiltAt != nil && sinceBuild(t.offer.BuiltAt, *have.BuiltAt) <= 0 && (have.Schema == 0 || have.Schema == t.offer.Schema) {
		built := *have.BuiltAt
		t.s.setDB(func(v *dbView) {
			v.DB, v.BuiltAt, v.State, v.ErrorCode, v.Bytes, v.Total, v.Digest = wire.ScanDBPresent, built, DBStateCurrent, "", 0, 0, ""
		})
		t.res.end = dbEndCurrent
		return nil
	}
	// The agent's offset is used only when it names this blob and lies inside it.
	var start int64
	if p := have.Partial; p != nil && p.Digest == t.offer.Digest && p.Offset >= 0 && p.Offset <= t.offer.Size {
		start = p.Offset
	}
	return t.send(start)
}

// send streams the blob from start, ends it and waits for the agent's report.
func (t *dbTransfer) send(start int64) error {
	blob, err := t.h.db.Open(t.offer.Schema, t.offer.Digest)
	if err != nil {
		t.reportAgent(dbwire.ErrFetchFailed)
		return t.fail(dbwire.ErrFetchFailed, fmt.Errorf("open the mirror's blob: %w", err))
	}
	defer func() { _ = blob.Close() }()
	if blob.Size() != t.offer.Size {
		t.reportAgent(dbwire.ErrFetchFailed)
		return t.fail(dbwire.ErrFetchFailed, fmt.Errorf("the mirror's blob is %d bytes, the build says %d", blob.Size(), t.offer.Size))
	}
	t.s.setDB(func(v *dbView) {
		v.State, v.ErrorCode, v.RetryAt = DBStateSyncing, "", time.Time{}
		v.Bytes, v.Total, v.Digest = start, t.offer.Size, t.offer.Digest
	})
	pace, endPace, err := t.h.startDBPace(t.ctx, t.s)
	if err != nil {
		return t.failIO("measure the link before the first byte", err)
	}
	defer endPace()

	buf := make([]byte, dbwire.MaxChunkBytes)
	for off := start; off < t.offer.Size; {
		// The agent may say it is stopping at any point.
		select {
		case f := <-t.in:
			t.spoke.Add(-1)
			return t.agentFrame(f)
		case <-t.super:
			return t.supersede()
		default:
		}
		n := int(min(int64(dbwire.MaxChunkBytes), t.offer.Size-off))
		if got, err := blob.ReadAt(buf[:n], off); got < n {
			t.reportAgent(dbwire.ErrFetchFailed)
			return t.fail(dbwire.ErrFetchFailed, fmt.Errorf("read the mirror's blob at %d: %w", off, errors.Join(err, io.ErrUnexpectedEOF)))
		}
		if err := t.writeChunk(pace, off, buf[:n]); err != nil {
			return err
		}
		off += int64(n)
		t.s.setDB(func(v *dbView) { v.Bytes = off })
	}
	if err := t.armWrite(); err != nil {
		return t.writeFailed("write the end of the DB", err)
	}
	if err := dbwire.WriteFrame(t.st, dbwire.End{T: dbwire.TypeEnd, Size: t.offer.Size}); err != nil {
		return t.afterWriteError("write the end of the DB", err)
	}
	// Nothing more goes out: the place in the server is free for another agent while this
	// one installs. The agent still holds the session's own slot.
	t.releasePlace()
	// A newer build promoted now waits: the agent is installing this one, and cancelling
	// would throw that away. The next round offers the newer.
	f, err := t.recv(DBInstallWait, nil)
	if err != nil {
		return t.failIO("wait for the agent to install the DB", err)
	}
	if f.err != nil || f.typ != dbwire.TypeInstalled {
		return t.agentFrame(f)
	}
	var inst dbwire.Installed
	if err := json.Unmarshal(f.body, &inst); err != nil {
		return t.fail(dbwire.ErrProtocol, errors.New("a db_installed frame that is not valid"))
	}
	if inst.Error != "" {
		err := t.fail(inst.Error, fmt.Errorf("the agent could not install the DB: %q", clip(inst.Error, 64)))
		t.res.installed = true
		return err
	}
	// The build recorded is the one the server sent and the agent says it installed.
	t.s.setDB(func(v *dbView) {
		v.DB, v.BuiltAt, v.State, v.ErrorCode, v.RetryAt = wire.ScanDBPresent, t.offer.BuiltAt, DBStateCurrent, "", time.Time{}
		v.Bytes, v.Total, v.Digest = t.offer.Size, t.offer.Size, ""
	})
	t.res.end = dbEndCurrent
	return nil
}

// writeChunk writes one chunk: its header, then its payload in the pieces the
// pacer allows.
func (t *dbTransfer) writeChunk(pace dbPace, off int64, payload []byte) error {
	hdr, err := dbwire.ChunkHeader(off, len(payload))
	if err != nil {
		return t.fail(dbwire.ErrProtocol, err)
	}
	if err := t.armWrite(); err != nil {
		return t.writeFailed("write a chunk", err)
	}
	if _, err := t.st.Write(hdr); err != nil {
		return t.afterWriteError("write a chunk", err)
	}
	for done := 0; done < len(payload); {
		m := min(len(payload)-done, pace.piece())
		if err := pace.wait(t.ctx, m); err != nil {
			return t.failIO("wait for the pacer", err)
		}
		if err := t.armWrite(); err != nil {
			return t.writeFailed("write a chunk", err)
		}
		if _, err := t.st.Write(payload[done : done+m]); err != nil {
			return t.afterWriteError("write a chunk", err)
		}
		done += m
	}
	return nil
}

// afterWriteError handles a write that failed. An agent that cancelled or refused
// closes the stream after it said so, so what it said is read before the failure
// is called a cut stream.
func (t *dbTransfer) afterWriteError(what string, err error) error {
	if f, rerr := t.recv(dbReaderGrace, nil); rerr == nil {
		return t.agentFrame(f)
	}
	return t.failIO(what, err)
}

// dbPace is what the chunk loop asks of the sender's pacer: the size of the next
// piece, and a wait until that many bytes may go out.
type dbPace interface {
	piece() int
	wait(ctx context.Context, n int) error
}
