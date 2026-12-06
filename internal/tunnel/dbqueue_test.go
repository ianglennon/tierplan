// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package tunnel_test

import (
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/internal/tunnel/tunneltest"
	"github.com/ianglennon/tierplan/proto/dbwire/dbwiretest"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
)

// The queue in front of the DB transfers (plan 31-14): a promotion spreads its offers
// over time, the server never runs more transfers than the cap, failures back off, and
// a cut transfer resumes.

// manualTimers is a tunnel.DBTimer that runs a callback only when the test says so, and
// remembers the delay each timer was armed with.
type manualTimers struct {
	mu     sync.Mutex
	timers []*manualTimer
	delays []time.Duration
}

type manualTimer struct {
	f       func()
	stopped bool
	fired   bool
}

func newManualTimers() *manualTimers { return &manualTimers{} }

// timer is the tunnel.DBTimer.
func (m *manualTimers) timer(d time.Duration, f func()) func() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	mt := &manualTimer{f: f}
	m.timers = append(m.timers, mt)
	m.delays = append(m.delays, d)
	return func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		was := !mt.stopped && !mt.fired
		mt.stopped = true
		return was
	}
}

// fire runs the callback of every timer that is armed and not stopped, and returns how
// many it ran. The callbacks run in the caller's goroutine, outside the lock.
func (m *manualTimers) fire() int {
	m.mu.Lock()
	var due []*manualTimer
	for _, mt := range m.timers {
		if !mt.stopped && !mt.fired {
			mt.fired = true
			due = append(due, mt)
		}
	}
	m.mu.Unlock()
	for _, mt := range due {
		mt.f()
	}
	return len(due)
}

// armed is how many timers wait to be fired.
func (m *manualTimers) armed() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, mt := range m.timers {
		if !mt.stopped && !mt.fired {
			n++
		}
	}
	return n
}

// seen is the delay of every timer armed so far, in the order they were armed.
func (m *manualTimers) seen() []time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.delays)
}

// olderFacts are the scan facts of an agent that reads schema and holds a DB built at
// builtAt.
func olderFacts(schema int, builtAt time.Time) *wire.ScanFacts {
	f := scanFacts()
	f.DB, f.DBSyncSchema, f.DBSchema = wire.ScanDBPresent, schema, schema
	f.DBUpdatedAt = builtAt.UTC().Format(time.RFC3339)
	return f
}

func TestPromotionFansOutUnderTheServerWideCap(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	src := newFakeDBSource() // the mirror has nothing at hello, so no agent is offered anything yet
	timers := newManualTimers()

	// DBRand answers a fixed list, and records the bound it was given.
	rands := []int64{0, int64(3 * time.Minute), int64(9 * time.Minute), int64(tunnel.PromotionSpread)}
	var drawn atomic.Int32
	var bound atomic.Int64
	srv := timed(t, func(h *tunnel.Hub) *tunnel.Hub {
		return h.WithScanSetting(&fixedSetting{setting: tunnel.ScanSettingOn}).WithDBSource(src).UnpacedDB().
			WithDBTimer(timers.timer).
			WithDBRand(func(n int64) int64 {
				bound.Store(n)
				return rands[(drawn.Add(1)-1)%int32(len(rands))] //nolint:gosec // G115: four values
			}).
			WithDBSettings(func() tunnel.DBSyncSettings { return tunnel.DBSyncSettings{Concurrency: 2} })
	})
	env := srv.NewEnvironment(t, "Production")

	hold := make(chan struct{})
	held := make(chan struct{}, 4)
	shared := &tunneltest.DBActivity{}
	peer := tunneltest.DBPeer{Hold: hold, Held: held, Shared: shared}
	older := olderFacts(blob.Schema, blob.UpdatedAt.Add(-48*time.Hour))
	var conns []*tunneltest.Conn
	var sessions []*tunnel.Session
	for _, node := range []string{"node-a", "node-b", "node-c", "node-d"} {
		c := enrolScanNode(t, srv, env, node, older)
		c.AnswerDB(t, peer)
		_ = c.OpenControl(t)
		s, err := srv.Hub.AwaitSession(testsupport.Context(t), c.Identity.AgentID, func(s *tunnel.Session) bool { return s != nil })
		if err != nil {
			t.Fatal(err)
		}
		conns, sessions = append(conns, c), append(sessions, s)
	}

	src.add(blob, blob.Schema)
	srv.Hub.DBPromoted(blob.Schema)

	// Each agent waits behind its own random delay, drawn from the injected source.
	if got, want := timers.armed(), 4; got != want {
		t.Fatalf("%d offers wait behind a timer, want %d", got, want)
	}
	delays := timers.seen()
	if want := int64(tunnel.PromotionSpread) + 1; bound.Load() != want {
		t.Errorf("the random source was asked for a number below %d, want %d", bound.Load(), want)
	}
	for _, d := range delays {
		if d < 0 || d > tunnel.PromotionSpread {
			t.Errorf("an offer was delayed %v, want 0 to %v", d, tunnel.PromotionSpread)
		}
	}
	got := make([]int64, len(delays))
	for i, d := range delays {
		got[i] = int64(d)
	}
	slices.Sort(got)
	if want := slices.Sorted(slices.Values(rands)); !slices.Equal(got, want) {
		t.Errorf("the delays were %v, want the values the random source gave: %v", got, want)
	}
	views := srv.Hub.DBViews(env.ID)
	if len(views) != 4 {
		t.Fatalf("DBViews returned %d agents, want 4", len(views))
	}
	for _, a := range views {
		if a.State != tunnel.DBStateQueued {
			t.Errorf("agent %s shows state %q while it waits, want %q", a.AgentID, a.State, tunnel.DBStateQueued)
		}
	}

	// Every timer fires: four agents are due and two places are open.
	if n := timers.fire(); n != 4 {
		t.Fatalf("%d timers fired, want 4", n)
	}
	testsupport.Await(t, "the first peer to hold", held)
	testsupport.Await(t, "the second peer to hold", held)
	if now, most := srv.Hub.DBServerActive(); now != 2 || most != 2 {
		t.Errorf("the hub runs %d transfers (most %d), want 2 under a cap of 2", now, most)
	}
	if n := shared.Active.Load(); n != 2 {
		t.Errorf("%d DB streams are open on the agents, want 2", n)
	}

	close(hold)
	for i, s := range sessions {
		awaitDB(t, s, func(a tunnel.AgentDB) bool { return a.State == tunnel.DBStateCurrent })
		if n := conns[i].DBStreams.Load(); n != 1 {
			t.Errorf("agent %d was opened %d DB streams, want 1", i, n)
		}
	}
	if m := shared.Max.Load(); m != 2 {
		t.Errorf("at most %d DB streams were open at once on the agents, want exactly 2", m)
	}
	if _, most := srv.Hub.DBServerActive(); most != 2 {
		t.Errorf("the hub ran at most %d transfers at once, want exactly 2", most)
	}
}
