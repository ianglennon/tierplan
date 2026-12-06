// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package tunnel_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/internal/tunnel/tunneltest"
	"github.com/ianglennon/tierplan/proto/dbwire"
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
	// arms hears of each timer as it is armed (a buffer that drops what does not fit).
	arms chan struct{}
}

type manualTimer struct {
	f       func()
	stopped bool
	fired   bool
}

func newManualTimers() *manualTimers { return &manualTimers{arms: make(chan struct{}, 64)} }

// timer is the tunnel.DBTimer.
func (m *manualTimers) timer(d time.Duration, f func()) func() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	mt := &manualTimer{f: f}
	m.timers = append(m.timers, mt)
	m.delays = append(m.delays, d)
	select {
	case m.arms <- struct{}{}:
	default:
	}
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

// bigBlob is a blob of size bytes that is not a real DB: the hub streams it without
// looking inside, and a test that cuts a transfer needs more than the fixture's few KiB.
func bigBlob(t *testing.T, size int) dbwiretest.Blob {
	t.Helper()
	base := dbwiretest.FixtureBlob(t)
	b := make([]byte, size)
	for i := range b {
		b[i] = byte(i*7 + i>>8)
	}
	sum := sha256.Sum256(b)
	return dbwiretest.Blob{Bytes: b, Digest: "sha256:" + hex.EncodeToString(sum[:]), Size: int64(size), UpdatedAt: base.UpdatedAt, Schema: base.Schema}
}

// awaitRetry waits for the view of s to show a failed transfer waiting to be retried at
// retryAt, with code as the failure.
func awaitRetry(t *testing.T, s *tunnel.Session, code string, retryAt time.Time) tunnel.AgentDB {
	t.Helper()
	return awaitDB(t, s, func(a tunnel.AgentDB) bool {
		return a.State == tunnel.DBStateRetrying && a.ErrorCode == code && a.RetryAt.Equal(retryAt)
	})
}

// A transfer cut by a disconnect resumes from the agent's .part offset on the next offer
// (edge VDB-02 concurrency): the bytes that arrived before the cut are not sent again.
func TestDBResumeContinuesAtTheAgentsPartialOffset(t *testing.T) {
	t.Parallel()
	blob := bigBlob(t, 1<<20)
	src := newFakeDBSource()
	src.add(blob, blob.Schema)
	srv := timed(t, dbHub(tunnel.ScanSettingOn, src))
	env := srv.NewEnvironment(t, "Production")
	facts := dbFacts(blob.Schema)

	first := srv.Dial(t, tunneltest.Agent{Token: env.Token, Scan: facts})
	if first.Welcome == nil {
		t.Fatalf("enrol was refused: %+v", first.Refuse)
	}
	first.AnswerDB(t, tunneltest.DBPeer{DropAfter: 300 << 10})
	_ = first.OpenControl(t)
	testsupport.Await(t, "the first connection to drop", first.Mux.CloseChan())
	have := first.DBBytes.Load()
	if have < 300<<10 || have >= blob.Size {
		t.Fatalf("the first connection received %d bytes before it dropped, want at least %d and less than the blob's %d", have, 300<<10, blob.Size)
	}
	firstSession := srv.Hub.Session(first.Identity.AgentID)

	id := first.Identity
	second := srv.Dial(t, tunneltest.Agent{Identity: &id, Scan: facts})
	if second.Welcome == nil {
		t.Fatalf("hello was refused: %+v", second.Refuse)
	}
	var got []byte
	var mu sync.Mutex
	second.AnswerDB(t, tunneltest.DBPeer{
		Have: func(o dbwire.Offer) any {
			return dbwire.Have{Partial: &dbwire.Partial{Digest: o.Digest, Offset: have}}
		},
		Installed: func(o dbwire.Offer, b []byte) dbwire.Installed {
			mu.Lock()
			got = append([]byte(nil), b...)
			mu.Unlock()
			built := o.BuiltAt
			return dbwire.Installed{Schema: o.Schema, BuiltAt: &built}
		},
	})
	_ = second.OpenControl(t)
	s, err := srv.Hub.AwaitSession(testsupport.Context(t), id.AgentID, func(s *tunnel.Session) bool { return s != nil && s != firstSession })
	if err != nil {
		t.Fatal(err)
	}
	awaitDB(t, s, func(a tunnel.AgentDB) bool { return a.State == tunnel.DBStateCurrent })

	// The fake agent refuses a chunk that does not start at its offset, so a transfer
	// that restarted at 0 would not have completed.
	mu.Lock()
	defer mu.Unlock()
	if !bytes.Equal(got, blob.Bytes[have:]) {
		t.Errorf("the second stream carried %d bytes, want the %d after offset %d", len(got), len(blob.Bytes[have:]), have)
	}
	total := first.DBBytes.Load() + second.DBBytes.Load()
	if total < blob.Size || total > blob.Size+dbwire.MaxChunkBytes {
		t.Errorf("%d bytes arrived over both streams, want the blob's %d plus at most one chunk", total, blob.Size)
	}
}

// Failures of one agent re-offer after 1, 2, 4 ... minutes up to an hour, the view shows
// the wait, and a success starts the count again (D-07).
func TestDBBackoffDoublesToAnHourAndASuccessResetsIt(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	src := newFakeDBSource()
	src.add(blob, blob.Schema)
	timers := newManualTimers()
	srv := timed(t, func(h *tunnel.Hub) *tunnel.Hub {
		return dbHub(tunnel.ScanSettingOn, src)(h).WithDBTimer(timers.timer).WithDBRand(func(int64) int64 { return 0 })
	})
	env := srv.NewEnvironment(t, "Production")

	var failing atomic.Bool
	failing.Store(true)
	c := enrolScanNode(t, srv, env, "node-a", dbFacts(blob.Schema))
	c.AnswerDB(t, tunneltest.DBPeer{Have: func(dbwire.Offer) any {
		if failing.Load() {
			return dbwire.Err{Code: dbwire.ErrNoSpace}
		}
		return dbwire.Have{}
	}})
	_ = c.OpenControl(t)
	s, err := srv.Hub.AwaitSession(testsupport.Context(t), c.Identity.AgentID, func(s *tunnel.Session) bool { return s != nil })
	if err != nil {
		t.Fatal(err)
	}

	// The server's clock stays where it is (moving it would make the hub drop an agent
	// that sends no heartbeat), so the wait shows in the view as the same offset from
	// the same time, and the test hears of each timer as it is armed.
	waits := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 32 * time.Minute, time.Hour, time.Hour}
	testsupport.Await(t, "the first offer to be delayed", timers.arms)
	awaitRetry(t, s, dbwire.ErrNoSpace, srv.Clock.Now().Add(waits[0]))
	for i := 1; i < len(waits); i++ {
		if n := timers.fire(); n != 1 {
			t.Fatalf("round %d: %d timers were armed, want 1", i, n)
		}
		testsupport.Await(t, "the next offer to be delayed", timers.arms)
		awaitRetry(t, s, dbwire.ErrNoSpace, srv.Clock.Now().Add(waits[i]))
	}
	if got := timers.seen(); !slices.Equal(got, waits) {
		t.Errorf("the offers were delayed %v, want %v", got, waits)
	}

	// The agent recovers: the next offer succeeds.
	failing.Store(false)
	if n := timers.fire(); n != 1 {
		t.Fatalf("%d timers were armed after the failures, want 1", n)
	}
	awaitDB(t, s, func(a tunnel.AgentDB) bool {
		return a.State == tunnel.DBStateCurrent && a.ErrorCode == "" && a.RetryAt.IsZero()
	})

	// A newer build fails again, and the wait starts at a minute, not at an hour.
	newer := dbwiretest.BuildBlob(t, dbwiretest.Options{UpdatedAt: blob.UpdatedAt.Add(24 * time.Hour)})
	src.add(newer, newer.Schema)
	failing.Store(true)
	srv.Hub.DBPromoted(newer.Schema)
	testsupport.Await(t, "the promotion to be delayed", timers.arms)
	if n := timers.fire(); n != 1 {
		t.Fatalf("%d timers were armed by the promotion, want 1", n)
	}
	testsupport.Await(t, "the failure to be delayed", timers.arms)
	awaitRetry(t, s, dbwire.ErrNoSpace, srv.Clock.Now().Add(time.Minute))
	seen := timers.seen()
	if tail := seen[len(seen)-2:]; !slices.Equal(tail, []time.Duration{0, time.Minute}) {
		t.Errorf("after the success the offers were delayed %v, want the promotion's 0 and then a minute", tail)
	}
}

// An installed digest_mismatch is retried once at once, from zero; a second one is a
// failed sync that backs off (D-07).
func TestDBBackoffRetriesADigestMismatchOnceAtOnce(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	mismatch := func(attempts *atomic.Int32, mismatches int32, sizes chan<- int) func(dbwire.Offer, []byte) dbwire.Installed {
		return func(o dbwire.Offer, b []byte) dbwire.Installed {
			sizes <- len(b)
			if attempts.Add(1) <= mismatches {
				return dbwire.Installed{Error: dbwire.ErrDigestMismatch}
			}
			built := o.BuiltAt
			return dbwire.Installed{Schema: o.Schema, BuiltAt: &built}
		}
	}

	t.Run("the second attempt installs", func(t *testing.T) {
		t.Parallel()
		src := newFakeDBSource()
		src.add(blob, blob.Schema)
		timers := newManualTimers()
		var attempts atomic.Int32
		sizes := make(chan int, 4)
		srv, c, s := dbAgent(t, func(h *tunnel.Hub) *tunnel.Hub {
			return dbHub(tunnel.ScanSettingOn, src)(h).WithDBTimer(timers.timer)
		}, dbFacts(blob.Schema), tunneltest.DBPeer{Installed: mismatch(&attempts, 1, sizes)})
		_ = c.OpenControl(t)
		awaitDB(t, s, func(a tunnel.AgentDB) bool { return a.State == tunnel.DBStateCurrent })
		_ = srv
		if n := c.DBStreams.Load(); n != 2 {
			t.Errorf("the agent was opened %d DB streams, want 2", n)
		}
		if got := timers.seen(); len(got) != 0 {
			t.Errorf("the retry was delayed (%v), want it at once", got)
		}
		close(sizes)
		for n := range sizes {
			if int64(n) != blob.Size {
				t.Errorf("a stream carried %d bytes, want the whole %d (from zero)", n, blob.Size)
			}
		}
		want := []dbRefusal{{blob.Schema, blob.Digest, dbwire.ErrDigestMismatch}}
		if got := src.refused(); !slices.Equal(got, want) {
			t.Errorf("the source was told %v, want %v", got, want)
		}
	})

	t.Run("a second mismatch is a failed sync", func(t *testing.T) {
		t.Parallel()
		src := newFakeDBSource()
		src.add(blob, blob.Schema)
		timers := newManualTimers()
		var attempts atomic.Int32
		sizes := make(chan int, 4)
		srv, c, s := dbAgent(t, func(h *tunnel.Hub) *tunnel.Hub {
			return dbHub(tunnel.ScanSettingOn, src)(h).WithDBTimer(timers.timer)
		}, dbFacts(blob.Schema), tunneltest.DBPeer{Installed: mismatch(&attempts, 2, sizes)})
		_ = c.OpenControl(t)
		awaitRetry(t, s, dbwire.ErrDigestMismatch, srv.Clock.Now().Add(time.Minute))
		if n := c.DBStreams.Load(); n != 2 {
			t.Errorf("the agent was opened %d DB streams, want 2", n)
		}
		if got := timers.seen(); !slices.Equal(got, []time.Duration{time.Minute}) {
			t.Errorf("the offers were delayed %v, want one minute after the second mismatch", got)
		}
		if got := len(src.refused()); got != 2 {
			t.Errorf("the source was told of %d refusals, want 2", got)
		}
	})
}

// Every error an agent reports when it installs goes to the mirror as a refusal of
// that digest (D-15); an offer the agent refused, which says nothing of the blob, does
// not.
func TestDBRefusalsReachTheSource(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	for _, tc := range []struct {
		name string
		peer tunneltest.DBPeer
		code string
		want []dbRefusal
	}{
		{"an install refused", tunneltest.DBPeer{Installed: func(dbwire.Offer, []byte) dbwire.Installed {
			return dbwire.Installed{Error: dbwire.ErrBadDBFile}
		}}, dbwire.ErrBadDBFile, []dbRefusal{{blob.Schema, blob.Digest, dbwire.ErrBadDBFile}}},
		{"an install refused with a code outside the set", tunneltest.DBPeer{Installed: func(dbwire.Offer, []byte) dbwire.Installed {
			return dbwire.Installed{Error: "<script>"}
		}}, dbwire.ErrProtocol, []dbRefusal{{blob.Schema, blob.Digest, dbwire.ErrProtocol}}},
		{"an offer refused", tunneltest.DBPeer{Have: func(dbwire.Offer) any { return dbwire.Err{Code: dbwire.ErrNoSpace} }}, dbwire.ErrNoSpace, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src := newFakeDBSource()
			src.add(blob, blob.Schema)
			srv, c, s := dbAgent(t, func(h *tunnel.Hub) *tunnel.Hub {
				return dbHub(tunnel.ScanSettingOn, src)(h).WithDBTimer(newManualTimers().timer)
			}, dbFacts(blob.Schema), tc.peer)
			_ = c.OpenControl(t)
			awaitRetry(t, s, tc.code, srv.Clock.Now().Add(time.Minute))
			if got := src.refused(); !slices.Equal(got, tc.want) {
				t.Errorf("the source was told %v, want %v", got, tc.want)
			}
		})
	}
}
