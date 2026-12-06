//go:build sc6

// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package tunnel

import (
	"context"
	"net"
	"time"
)

// SC6OpenStream opens a raw stream on the session's multiplexer and writes its kind
// byte, as the hub does for every stream it opens. The SC6 throttled-link harness
// (sc6_test.go) uses it to hold a shell and a log follow open next to a DB transfer,
// and to carry the DB bytes, without the stream limits the production openers apply.
func SC6OpenStream(s *Session, kind byte) (net.Conn, error) {
	st, err := s.ym.OpenStream()
	if err != nil {
		return nil, err
	}
	if _, err := st.Write([]byte{kind}); err != nil {
		_ = st.Close()
		return nil, err
	}
	return st, nil
}

// SC6Ping sends one multiplexer ping and returns its round trip. It returns when ctx
// ends, even if the pong has not come; the ping itself is bounded by the session's
// write timeout.
func SC6Ping(ctx context.Context, s *Session) (time.Duration, error) {
	type result struct {
		d   time.Duration
		err error
	}
	ch := make(chan result, 1)
	go func() {
		d, err := s.ym.Ping()
		ch <- result{d, err}
	}()
	select {
	case r := <-ch:
		return r.d, r.err
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// SC6ProdPacer is the pacer the DB transfer ships with (newSessionPacer, the default
// settings), for the SC6 re-run of the phase gate (D-03). The harness paces its DB stream
// through it exactly as the chunk loop does: a Wait before each Piece.
type SC6ProdPacer struct {
	p      *pacer
	s      *Session
	slots  int
	cancel context.CancelFunc
	done   chan struct{}
}

// SC6Pacer builds the production pacer of s with the default DB sync settings. The
// harness opens its shell and log follow as raw streams, which hold no interactive slot,
// so with interactive set it takes two slots on s for the pacer's lifetime: the ceiling
// then reads the trickle (D-06) as it does with a real shell and log follow open. Stop
// gives them back.
func SC6Pacer(s *Session, interactive bool) *SC6ProdPacer {
	pp := &SC6ProdPacer{p: newSessionPacer(s, func() DBSyncSettings { return DBSyncSettings{} }), s: s}
	if interactive {
		for range 2 {
			if s.acquireInteractive() {
				pp.slots++
			}
		}
	}
	return pp
}

// Start takes the pacer's base from pings before the first byte and starts its sampling,
// as startDBPace does.
func (pp *SC6ProdPacer) Start(ctx context.Context) error {
	pctx, cancel := context.WithCancel(ctx)
	if err := pp.p.start(pctx); err != nil {
		cancel()
		return err
	}
	pp.cancel = cancel
	pp.done = make(chan struct{})
	go func() {
		defer close(pp.done)
		pp.p.run(pctx)
	}()
	return nil
}

// Stop ends the sampling and releases the interactive slots the pacer took.
func (pp *SC6ProdPacer) Stop() {
	if pp.cancel != nil {
		pp.cancel()
		<-pp.done
		pp.cancel = nil
	}
	for ; pp.slots > 0; pp.slots-- {
		pp.s.releaseInteractive()
	}
}

// Piece is the most bytes one write carries.
func (pp *SC6ProdPacer) Piece() int { return pp.p.piece() }

// Wait blocks until n more bytes may go out.
func (pp *SC6ProdPacer) Wait(ctx context.Context, n int) error { return pp.p.wait(ctx, n) }

// Rate is the rate the law holds now, in bytes a second.
func (pp *SC6ProdPacer) Rate() float64 { return pp.p.currentRate() }
