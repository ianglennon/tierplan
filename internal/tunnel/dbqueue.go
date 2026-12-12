// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package tunnel

import (
	"context"
	"math/rand/v2"
	"sort"
	"time"

	"github.com/ianglennon/tierplan/proto/dbwire"
)

// The queue in front of the DB transfers (phase 31, D-05, D-07, D-12): a promotion
// reaches every due agent behind a random delay, no more than DBSyncSettings.Concurrency
// transfers run in the whole server, and an agent's failures are retried with backoff.

const (
	// PromotionSpread is the longest random delay a promotion puts in front of an
	// agent's offer, so a swarm of agents does not pull at once (D-05).
	PromotionSpread = 15 * time.Minute
)

// DBTimer runs f after d and returns a function that stops it, reporting whether it
// did so before f started. f must not be run before DBTimer returns: the hub calls
// DBTimer with a lock held that f takes.
type DBTimer func(d time.Duration, f func()) (stop func() bool)

// DBRand returns a number in [0, n), the source of the random delay of a promotion.
type DBRand func(n int64) int64

// defaultDBTimer is the timer a hub uses when WithDBTimer gave none.
func defaultDBTimer(d time.Duration, f func()) func() bool {
	return time.AfterFunc(d, f).Stop
}

// defaultDBRand is the random source a hub uses when WithDBRand gave none.
func defaultDBRand(n int64) int64 {
	return rand.Int64N(n) //nolint:gosec // G404: a delay that spreads load is not a secret
}

// WithDBTimer sets the timer that delays an offer. A nil timer keeps the default
// (time.AfterFunc). Call it before the hub serves.
func (h *Hub) WithDBTimer(t DBTimer) *Hub {
	h.dbTimer = t
	return h
}

// WithDBRand sets the source of the random delay of a promotion. A nil function keeps
// the default (math/rand/v2). Call it before the hub serves.
func (h *Hub) WithDBRand(r DBRand) *Hub {
	h.dbRand = r
	return h
}

// maxBackoffSteps is how many doublings from a minute reach the hour that caps the
// wait: 1, 2, 4, 8, 16, 32 minutes, then an hour.
const maxBackoffSteps = 6

// dbBackoff is how long to wait after a failure when n failures in a row came before
// it (D-07): a minute for the first, doubling each time, never more than an hour.
func dbBackoff(n int) time.Duration {
	return min(time.Minute<<min(max(n, 0), maxBackoffSteps), time.Hour)
}

// dbQueue is the offer a session has waiting, whether it is the random delay of a
// promotion or the backoff of a failure. At most one timer is armed for a session.
type dbQueue struct {
	// stop stops the armed timer; nil when none is armed.
	stop func() bool
	// gen numbers the armed timer, so the callback of a timer that was replaced
	// finds it is no longer the one wanted.
	gen uint64
	// due is when the armed timer fires.
	due time.Time
	// run is the transfer that holds a place in the server, nil when none does.
	run *dbRun
}

// dbRun is a transfer that has a place in the server and is about to send, or sends,
// one build.
type dbRun struct {
	// built is the build being sent; zero until the transfer has chosen it.
	built time.Time
	// super is closed when a build newer than built is promoted.
	super  chan struct{}
	closed bool
}

// beginDBRun registers a transfer that is about to choose its build.
func (s *Session) beginDBRun() *dbRun {
	r := &dbRun{super: make(chan struct{})}
	s.dbMu.Lock()
	s.dbq.run = r
	s.dbMu.Unlock()
	return r
}

// setDBRunBuild records the build r sends. It reports false when a build was promoted
// since r began, so the choice may be out of date and must be made again.
func (s *Session) setDBRunBuild(r *dbRun, built time.Time) bool {
	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	if r.closed {
		return false
	}
	r.built = built
	return true
}

// endDBRun ends the registration of r.
func (s *Session) endDBRun(r *dbRun) {
	s.dbMu.Lock()
	if s.dbq.run == r {
		s.dbq.run = nil
	}
	s.dbMu.Unlock()
}

// notePromoted tells a running transfer that a build built at t was promoted, and
// reports whether the session has one. The transfer is cancelled when t is newer than
// the build it sends, or than the one it has not yet chosen.
func (s *Session) notePromoted(t time.Time) (running bool) {
	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	r := s.dbq.run
	if r == nil {
		return false
	}
	if !r.closed && (r.built.IsZero() || sinceBuild(t, r.built) > 0) {
		r.closed = true
		close(r.super)
	}
	return true
}

// acquireDBServer waits until fewer than the settings' Concurrency transfers run in
// the whole server, and takes a place. The setting is read at each attempt, so a
// change applies to the next transfer. onWait, when not nil, is called once before
// the first wait. A context that ends gives up with its error.
func (h *Hub) acquireDBServer(ctx context.Context, onWait func()) error {
	waited := false
	for {
		// Read before the lock: a settings function may take locks of its own.
		limit := h.dbSettingsNow().Concurrency
		h.dbsMu.Lock()
		if h.dbsRunning < limit {
			h.dbsRunning++
			h.dbsMax = max(h.dbsMax, h.dbsRunning)
			h.dbsMu.Unlock()
			return nil
		}
		if h.dbsWake == nil {
			h.dbsWake = make(chan struct{})
		}
		wake := h.dbsWake
		h.dbsMu.Unlock()
		if !waited && onWait != nil {
			onWait()
		}
		waited = true
		select {
		case <-wake:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// releaseDBServer gives a server-wide place back and wakes the transfers waiting for
// one.
func (h *Hub) releaseDBServer() {
	h.dbsMu.Lock()
	h.dbsRunning--
	if h.dbsWake != nil {
		close(h.dbsWake)
		h.dbsWake = nil
	}
	h.dbsMu.Unlock()
}

// timerFor is the hub's DBTimer.
func (h *Hub) timerFor() DBTimer {
	if h.dbTimer != nil {
		return h.dbTimer
	}
	return defaultDBTimer
}

// randFor is the hub's DBRand.
func (h *Hub) randFor() DBRand {
	if h.dbRand != nil {
		return h.dbRand
	}
	return defaultDBRand
}

// liveSessions is every registered session, ordered by agent ID so the delays of a
// promotion are drawn in a fixed order.
func (h *Hub) liveSessions() []*Session {
	h.mu.Lock()
	out := make([]*Session, 0, len(h.sessions))
	for _, s := range h.sessions {
		out = append(out, s)
	}
	h.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].AgentID < out[j].AgentID })
	return out
}

// DBPromoted tells the hub the mirror promoted a new build of schema (D-12). Each
// live agent that reads that schema, is eligible as at hello and holds an older
// build is put in the queue behind a random delay of 0 to PromotionSpread. It
// returns at once.
func (h *Hub) DBPromoted(schema int) {
	if h.db == nil || schema <= 0 || schema > dbwire.MaxSchema {
		return
	}
	build, ok := h.db.Latest(schema)
	if !ok {
		return
	}
	for _, s := range h.liveSessions() {
		if s.Facts.Scan == nil || s.Facts.Scan.DBSyncSchema != schema || !h.scanOn(s) {
			continue
		}
		// A transfer that is running is cancelled if it sends an older build, and its
		// next round offers the new one: no timer is needed.
		if s.notePromoted(build.BuiltAt) {
			continue
		}
		// A transfer that waits for a place in the server has not chosen its build yet: it reads the mirror once
		// it has one, so it sends this build. An offer now would only fail on the session's busy slot.
		if s.dbBusy() {
			continue
		}
		if !h.worthOffering(s, schema, build) {
			continue
		}
		// An agent that holds no DB at all cannot scan until it gets one, as on the first promotion after
		// scanning is turned on, so it is offered at once. The transfer queue's caps still pace a swarm of them.
		// An agent that holds an older build keeps scanning with it, so its offer is spread (D-05).
		var d time.Duration
		if !s.dbSnapshot().BuiltAt.IsZero() {
			spread := int64(PromotionSpread)
			d = time.Duration(min(max(h.randFor()(spread+1), 0), spread))
		}
		h.armDBOffer(s, d, DBStateQueued)
	}
}

// scanOn reports whether the scan setting of s's environment is on.
func (h *Hub) scanOn(s *Session) bool {
	return h.scanSetting != nil && h.scanSetting.ScanSetting(s.EnvID) == ScanSettingOn
}

// armDBOffer arms the timer that offers s the mirror's DB after d, and shows state in
// the session's view. A session that already has a timer keeps it unless the new one
// would fire sooner.
func (h *Hub) armDBOffer(s *Session, d time.Duration, state string) {
	due := h.now().Add(d)
	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	// A session that has ended has no use for a timer, and stopDBTimer, which ends
	// them, runs after done is closed and takes this lock.
	select {
	case <-s.done:
		return
	default:
	}
	if s.dbq.stop != nil && !due.Before(s.dbq.due) {
		return
	}
	if s.dbq.stop != nil {
		s.dbq.stop()
	}
	s.dbq.gen++
	gen := s.dbq.gen
	s.dbq.due = due
	s.dbq.stop = h.timerFor()(d, func() { h.dbTimerFired(s, gen) })
	s.setDBLocked(func(v *dbView) {
		v.State = state
		v.RetryAt = time.Time{}
		if state == DBStateRetrying {
			v.RetryAt = due
		}
	})
}

// dbTimerFired is the callback of an armed timer: the agent's turn has come.
func (h *Hub) dbTimerFired(s *Session, gen uint64) {
	s.dbMu.Lock()
	if s.dbq.gen != gen || s.dbq.stop == nil {
		s.dbMu.Unlock()
		return
	}
	s.dbq.stop = nil
	s.dbMu.Unlock()
	if s.isGone() {
		return
	}
	h.offerDB(s)
}

// stopDBTimer stops the session's armed timer, if any; the session has ended.
func (s *Session) stopDBTimer() {
	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	if s.dbq.stop != nil {
		s.dbq.stop()
		s.dbq.stop = nil
	}
	s.dbq.gen++
}

// lifeCtx is a context that ends when the session does.
func (s *Session) lifeCtx() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		select {
		case <-s.done:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// dbSchemaOf is the schema s's scanner reads, when it is one the hub may serve.
func dbSchemaOf(s *Session) (int, bool) {
	if s.Facts.Scan == nil {
		return 0, false
	}
	schema := s.Facts.Scan.DBSyncSchema
	return schema, schema > 0 && schema <= dbwire.MaxSchema
}

// currentBuild is the build the hub would offer s now: the mirror's newest of the
// schema s reads, when the scan setting is on and the build is worth offering. It is
// what offerDB and a transfer that waited for its place both ask.
func (h *Hub) currentBuild(s *Session) (DBBuild, bool) {
	schema, ok := dbSchemaOf(s)
	if h.db == nil || !ok || !h.scanOn(s) {
		return DBBuild{}, false
	}
	build, ok := h.db.Latest(schema)
	if !ok || !h.worthOffering(s, schema, build) {
		return DBBuild{}, false
	}
	return build, true
}
