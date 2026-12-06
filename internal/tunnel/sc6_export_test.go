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
