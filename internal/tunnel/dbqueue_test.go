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
	"github.com/ianglennon/tierplan/proto/scanwire"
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

// helloDone opens the agent's control stream and returns once the hub has processed what
// follows the hello (the offer decision comes first), by sending a heartbeat and waiting
// for it to be read. A test that fills the mirror after this knows no offer was made.
func helloDone(t *testing.T, srv *tunneltest.Server, c *tunneltest.Conn) *tunnel.Session {
	t.Helper()
	const clockMs = 616161
	ctl := c.OpenControl(t)
	s, err := srv.Hub.AwaitSession(testsupport.Context(t), c.Identity.AgentID, func(s *tunnel.Session) bool { return s != nil })
	if err != nil {
		t.Fatal(err)
	}
	tunneltest.SendHeartbeat(t, ctl, true, clockMs)
	if _, err := s.AwaitStatus(testsupport.Context(t), func(st tunnel.SessionStatus) bool { return st.ClockMs == clockMs }); err != nil {
		t.Fatal(err)
	}
	return s
}

// olderFacts are the scan facts of an agent that reads schema and holds a DB built at
// builtAt.
func olderFacts(schema int, builtAt time.Time) *wire.ScanFacts {
	f := scanFacts()
	f.DB, f.DBSyncSchema, f.DBSchema = wire.ScanDBPresent, schema, schema
	f.DBUpdatedAt = builtAt.UTC().Format(time.RFC3339)
	return f
}

// TestPromotionOffersAnAgentWithNoDBAtOnce: an agent that holds no DB cannot scan until it gets one, as on the first
// promotion after scanning is turned on, so a promotion offers it at once. An agent that holds an older build keeps
// its random spread (D-05). Found by the v0.3.0 scan check: the first DB reached a fresh agent about 12 minutes after
// the mirror promoted it, while its first-pass scans had already failed db_missing.
func TestPromotionOffersAnAgentWithNoDBAtOnce(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	src := newFakeDBSource() // the mirror has nothing at hello, as on a fresh install
	timers := newManualTimers()
	srv := timed(t, func(h *tunnel.Hub) *tunnel.Hub {
		return h.WithScanSetting(&fixedSetting{setting: tunnel.ScanSettingOn}).WithDBSource(src).UnpacedDB().
			WithDBTimer(timers.timer).
			WithDBRand(func(int64) int64 { return int64(9 * time.Minute) })
	})
	env := srv.NewEnvironment(t, "Production")

	none := scanFacts()
	none.DB, none.DBSyncSchema, none.DBSchema = wire.ScanDBAbsent, blob.Schema, blob.Schema
	fresh := enrolScanNode(t, srv, env, "node-fresh", none)
	helloDone(t, srv, fresh)
	older := enrolScanNode(t, srv, env, "node-older", olderFacts(blob.Schema, blob.UpdatedAt.Add(-48*time.Hour)))
	helloDone(t, srv, older)
	if n := timers.armed(); n != 0 {
		t.Fatalf("%d offers wait before the mirror holds a DB, want 0", n)
	}

	src.add(blob, blob.Schema)
	srv.Hub.DBPromoted(blob.Schema)

	delays := timers.seen()
	slices.Sort(delays)
	if want := []time.Duration{0, 9 * time.Minute}; !slices.Equal(delays, want) {
		t.Errorf("the offers were delayed %v, want %v: none for the agent with no DB, the spread for the older one", delays, want)
	}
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
		s := helloDone(t, srv, c)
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
	// The hub gives back its server-wide place once db_end is written (B-WR-06), so a
	// finished sender's stream may still be open on its agent (installing) while the next
	// transfer starts. The cap is on sending, which DBServerActive pins below; the agents
	// may see up to all four streams open at once, and must have seen at least the two the
	// cap allows.
	if m := shared.Max.Load(); m < 2 || m > 4 {
		t.Errorf("at most %d DB streams were open at once on the agents, want 2 to 4", m)
	}
	if _, most := srv.Hub.DBServerActive(); most != 2 {
		t.Errorf("the hub ran at most %d transfers at once, want exactly 2", most)
	}
}

// A transfer gives back its place in the whole server once the last byte is sent, not
// when the agent has installed: with one place, a second agent is served while the first
// is still installing (B-WR-06).
func TestServerPlaceIsFreeWhileTheAgentInstalls(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	src := newFakeDBSource()
	src.add(blob, blob.Schema)
	srv := timed(t, func(h *tunnel.Hub) *tunnel.Hub {
		return dbHub(tunnel.ScanSettingOn, src)(h).
			WithDBSettings(func() tunnel.DBSyncSettings { return tunnel.DBSyncSettings{Concurrency: 1} })
	})
	env := srv.NewEnvironment(t, "Production")

	// Both agents install slowly: each says so, then waits until the test lets it go.
	installing := make(chan struct{}, 2)
	release := make(chan struct{})
	peer := tunneltest.DBPeer{Installed: func(o dbwire.Offer, _ []byte) dbwire.Installed {
		installing <- struct{}{}
		<-release
		built := o.BuiltAt
		return dbwire.Installed{Schema: o.Schema, BuiltAt: &built}
	}}
	var sessions []*tunnel.Session
	for _, node := range []string{"node-a", "node-b"} {
		c := enrolScanNode(t, srv, env, node, dbFacts(blob.Schema))
		c.AnswerDB(t, peer)
		sessions = append(sessions, helloDone(t, srv, c))
	}
	// The second can be served only because the first gave its place back after db_end.
	testsupport.Await(t, "the first agent to be installing", installing)
	testsupport.Await(t, "the second agent to be installing while the first still is", installing)
	close(release)
	for _, s := range sessions {
		awaitDB(t, s, func(a tunnel.AgentDB) bool { return a.State == tunnel.DBStateCurrent })
	}
	if _, most := srv.Hub.DBServerActive(); most != 1 {
		t.Errorf("the hub ran at most %d transfers at once, want 1 under a cap of 1", most)
	}
	if now, _ := srv.Hub.DBServerActive(); now != 0 {
		t.Errorf("the hub still holds %d places after every transfer ended, want 0", now)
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
		}}, dbwire.ErrInstallFailed, []dbRefusal{{blob.Schema, blob.Digest, dbwire.ErrInstallFailed}}},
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

// A scan that comes back db_missing makes the hub offer the agent a DB, under the same
// eligibility as at hello (D-12).
func TestDBMissingScanResultOffersADB(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	for _, tc := range []struct {
		name    string
		setting tunnel.ScanSetting
		offered bool
	}{
		{"the setting is on", tunnel.ScanSettingOn, true},
		{"the setting is unset", tunnel.ScanSettingUnset, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src := newFakeDBSource() // the mirror has nothing at hello, so the hello offers nothing
			srv := timed(t, dbHub(tc.setting, src))
			env := srv.NewEnvironment(t, "Production")
			c := srv.Dial(t, tunneltest.Agent{Token: env.Token, Scan: dbFacts(blob.Schema)})
			if c.Welcome == nil {
				t.Fatalf("enrol was refused: %+v", c.Refuse)
			}
			c.AnswerScanAndDB(t, func(req scanwire.ScanRequest) []any {
				return []any{scanwire.ScanResult{T: scanwire.TypeScanResult, JobID: req.JobID, Error: scanwire.ErrDBMissing}}
			}, nil, tunneltest.DBPeer{})
			s := helloDone(t, srv, c)
			src.add(blob, blob.Schema)

			res, err := srv.Hub.Scan(testsupport.Context(t), c.Identity.AgentID, scanwire.ScanRequest{JobID: "job-1", Image: "nginx:1.27"}, nil)
			if err != nil || res.Error != scanwire.ErrDBMissing {
				t.Fatalf("Hub.Scan = %+v, %v; want the db_missing result", res, err)
			}
			if !tc.offered {
				// The hub decides before Hub.Scan returns whether to open a stream.
				if n := c.DBStreams.Load(); n != 0 {
					t.Errorf("the agent was opened %d DB streams, want none", n)
				}
				return
			}
			awaitDB(t, s, func(a tunnel.AgentDB) bool { return a.State == tunnel.DBStateCurrent })
			if n := c.DBStreams.Load(); n != 1 {
				t.Errorf("the agent was opened %d DB streams, want 1", n)
			}
		})
	}
}

// An agent that said at hello it holds the mirror's build, and then lost its DB (the
// scan setting went off and on, the scanner volume was recreated), is offered the DB when
// its next scan comes back db_missing: the result is the agent's own word, and it
// outranks the build the hello named (D-12).
func TestDBMissingScanResultOffersADBToAnAgentThatHeldTheBuildAtHello(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	src := newFakeDBSource()
	src.add(blob, blob.Schema) // the hello reports this very build, so it offers nothing
	srv := timed(t, dbHub(tunnel.ScanSettingOn, src))
	env := srv.NewEnvironment(t, "Production")
	c := srv.Dial(t, tunneltest.Agent{Token: env.Token, Scan: olderFacts(blob.Schema, blob.UpdatedAt)})
	if c.Welcome == nil {
		t.Fatalf("enrol was refused: %+v", c.Refuse)
	}
	c.AnswerScanAndDB(t, func(req scanwire.ScanRequest) []any {
		return []any{scanwire.ScanResult{T: scanwire.TypeScanResult, JobID: req.JobID, Error: scanwire.ErrDBMissing}}
	}, nil, tunneltest.DBPeer{})
	s := helloDone(t, srv, c)
	if n := c.DBStreams.Load(); n != 0 {
		t.Fatalf("the agent was opened %d DB streams at hello, want none: it held the build", n)
	}

	res, err := srv.Hub.Scan(testsupport.Context(t), c.Identity.AgentID, scanwire.ScanRequest{JobID: "job-1", Image: "nginx:1.27"}, nil)
	if err != nil || res.Error != scanwire.ErrDBMissing {
		t.Fatalf("Hub.Scan = %+v, %v; want the db_missing result", res, err)
	}
	awaitDB(t, s, func(a tunnel.AgentDB) bool { return a.State == tunnel.DBStateCurrent })
	if n := c.DBStreams.Load(); n != 1 {
		t.Errorf("the agent was opened %d DB streams, want 1", n)
	}
}

// A build promoted while an older one is sent ends that transfer with db_cancel
// superseded and is offered once the stream has ended.
func TestSupersedeCancelsTheOlderTransferAndOffersTheNewer(t *testing.T) {
	t.Parallel()
	older := dbwiretest.FixtureBlob(t)
	newer := dbwiretest.BuildBlob(t, dbwiretest.Options{UpdatedAt: older.UpdatedAt.Add(24 * time.Hour)})
	src := newFakeDBSource()
	src.add(older, older.Schema)

	hold := make(chan struct{})
	held := make(chan struct{}, 2)
	installed := make(chan dbwire.Offer, 2)
	srv, c, s := dbAgent(t, dbHub(tunnel.ScanSettingOn, src), dbFacts(older.Schema), tunneltest.DBPeer{
		Hold: hold, Held: held,
		Installed: func(o dbwire.Offer, _ []byte) dbwire.Installed {
			installed <- o
			built := o.BuiltAt
			return dbwire.Installed{Schema: o.Schema, BuiltAt: &built}
		},
	})
	_ = c.OpenControl(t)
	testsupport.Await(t, "the peer to hold the transfer of the older build", held)

	src.add(newer, newer.Schema)
	srv.Hub.DBPromoted(newer.Schema)
	if reason := testsupport.Await(t, "the hub to cancel the older transfer", c.DBCancels); reason != dbwire.CancelSuperseded {
		t.Errorf("the hub cancelled with reason %q, want %q", reason, dbwire.CancelSuperseded)
	}
	close(hold)
	a := awaitDB(t, s, func(a tunnel.AgentDB) bool { return a.State == tunnel.DBStateCurrent })
	if !a.BuiltAt.Equal(newer.UpdatedAt) {
		t.Errorf("the view holds build %v, want the newer %v", a.BuiltAt, newer.UpdatedAt)
	}
	if o := testsupport.Await(t, "the newer build to be installed", installed); o.Digest != newer.Digest {
		t.Errorf("the agent installed %s, want the newer %s", o.Digest, newer.Digest)
	}
	if n := c.DBStreams.Load(); n != 2 {
		t.Errorf("the agent was opened %d DB streams, want 2 (the superseded one and the newer)", n)
	}
}

// The agent is still tearing a cancelled transfer down when the offer of the newer build
// arrives, and answers busy. That is no failure: the hub offers again after a few seconds
// and counts nothing, so the agent is not left a minute behind for a supersede (B-WR-02).
func TestBusyAfterASupersedeIsAShortRearmNotAFailure(t *testing.T) {
	t.Parallel()
	older := dbwiretest.FixtureBlob(t)
	newer := dbwiretest.BuildBlob(t, dbwiretest.Options{UpdatedAt: older.UpdatedAt.Add(24 * time.Hour)})
	src := newFakeDBSource()
	src.add(older, older.Schema)

	timers := newManualTimers()
	hold := make(chan struct{})
	held := make(chan struct{}, 4)
	var offers atomic.Int32
	srv, c, s := dbAgent(t, func(h *tunnel.Hub) *tunnel.Hub {
		return dbHub(tunnel.ScanSettingOn, src)(h).WithDBTimer(timers.timer)
	}, dbFacts(older.Schema), tunneltest.DBPeer{
		Hold: hold, Held: held,
		Have: func(dbwire.Offer) any {
			// The cancelled stream never reaches this: the peer ends it on the db_cancel.
			if offers.Add(1) == 1 {
				return dbwire.Err{Code: dbwire.ErrBusy} // the agent has not freed its slot yet
			}
			return dbwire.Have{}
		},
	})
	_ = c.OpenControl(t)
	testsupport.Await(t, "the peer to hold the transfer of the older build", held)
	src.add(newer, newer.Schema)
	srv.Hub.DBPromoted(newer.Schema)
	testsupport.Await(t, "the hub to cancel the older transfer", c.DBCancels)
	close(hold)

	// The second offer is answered busy: the view is queued with no error, and the one
	// timer armed is the short re-arm, not the minute of a first failure.
	a := awaitDB(t, s, func(a tunnel.AgentDB) bool { return a.State == tunnel.DBStateQueued && offers.Load() >= 1 })
	if a.ErrorCode != "" || !a.RetryAt.IsZero() {
		t.Errorf("the view after the busy answer is %+v, want queued with no error and no retry time", a)
	}
	testsupport.Await(t, "the short re-arm", timers.arms)
	if got := timers.seen(); !slices.Equal(got, []time.Duration{tunnel.DBBusyRearm}) {
		t.Fatalf("the timers armed were %v, want one of %v", got, tunnel.DBBusyRearm)
	}
	if n := timers.fire(); n != 1 {
		t.Fatalf("fired %d timers, want 1", n)
	}
	a = awaitDB(t, s, func(a tunnel.AgentDB) bool { return a.State == tunnel.DBStateCurrent })
	if !a.BuiltAt.Equal(newer.UpdatedAt) {
		t.Errorf("the view holds build %v, want the newer %v", a.BuiltAt, newer.UpdatedAt)
	}
	if got := timers.seen(); len(got) != 1 {
		t.Errorf("the timers armed were %v, want only the re-arm: nothing failed", got)
	}
}

// A busy answer that does not follow a supersede is an ordinary failure with a backoff.
func TestBusyWithoutASupersedeIsAFailure(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	src := newFakeDBSource()
	src.add(blob, blob.Schema)
	srv, c, s := dbAgent(t, func(h *tunnel.Hub) *tunnel.Hub {
		return dbHub(tunnel.ScanSettingOn, src)(h).WithDBTimer(newManualTimers().timer)
	}, dbFacts(blob.Schema), tunneltest.DBPeer{Have: func(dbwire.Offer) any { return dbwire.Err{Code: dbwire.ErrBusy} }})
	_ = c.OpenControl(t)
	awaitRetry(t, s, dbwire.ErrBusy, srv.Clock.Now().Add(time.Minute))
}

// A transfer stopped between two chunks is cancelled at the next one, with the chunk that
// was being written whole, and the newer build follows.
func TestSupersedeCancelsBetweenChunks(t *testing.T) {
	t.Parallel()
	older := bigBlob(t, 1<<20)
	newer := dbwiretest.BuildBlob(t, dbwiretest.Options{UpdatedAt: older.UpdatedAt.Add(24 * time.Hour)})
	src := newFakeDBSource()
	src.add(older, older.Schema)

	// The gate stops the first piece of the first chunk until the test lets it go.
	var once sync.Once
	stopped := make(chan struct{})
	release := make(chan struct{})
	gate := func() {
		once.Do(func() {
			close(stopped)
			<-release
		})
	}
	installed := make(chan dbwire.Offer, 2)
	srv, c, s := dbAgent(t, func(h *tunnel.Hub) *tunnel.Hub {
		return h.WithScanSetting(&fixedSetting{setting: tunnel.ScanSettingOn}).WithDBSource(src).GatedDB(gate)
	}, dbFacts(older.Schema), tunneltest.DBPeer{
		Installed: func(o dbwire.Offer, _ []byte) dbwire.Installed {
			installed <- o
			built := o.BuiltAt
			return dbwire.Installed{Schema: o.Schema, BuiltAt: &built}
		},
	})
	_ = c.OpenControl(t)
	testsupport.Await(t, "the transfer to stop before its first piece", stopped)

	src.add(newer, newer.Schema)
	srv.Hub.DBPromoted(newer.Schema)
	close(release)
	if reason := testsupport.Await(t, "the hub to cancel the older transfer", c.DBCancels); reason != dbwire.CancelSuperseded {
		t.Errorf("the hub cancelled with reason %q, want %q", reason, dbwire.CancelSuperseded)
	}
	awaitDB(t, s, func(a tunnel.AgentDB) bool {
		return a.State == tunnel.DBStateCurrent && a.BuiltAt.Equal(newer.UpdatedAt)
	})
	if o := testsupport.Await(t, "the newer build to be installed", installed); o.Digest != newer.Digest {
		t.Errorf("the agent installed %s, want the newer %s", o.Digest, newer.Digest)
	}
	// The chunk being written when the promotion came was finished, and no other of the
	// older build was sent: one whole chunk of it and the newer build's bytes.
	if got, want := c.DBBytes.Load(), int64(dbwire.MaxChunkBytes)+newer.Size; got != want {
		t.Errorf("the agent received %d bytes, want %d (one chunk of the older build and all of the newer)", got, want)
	}
}

// With MinBehind set, an agent that holds a DB is offered a promoted build only when it
// is at least that much newer; an agent with no DB is always offered one (D-12).
func TestMinBehindOffersOnlyABuildFarEnoughAhead(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	for _, tc := range []struct {
		name      string
		minBehind time.Duration
		facts     *wire.ScanFacts
		offered   bool
	}{
		{"12h, an agent 6h behind", 12 * time.Hour, olderFacts(blob.Schema, blob.UpdatedAt.Add(-6*time.Hour)), false},
		{"12h, an agent 13h behind", 12 * time.Hour, olderFacts(blob.Schema, blob.UpdatedAt.Add(-13*time.Hour)), true},
		{"12h, an agent with no DB", 12 * time.Hour, dbFacts(blob.Schema), true},
		{"no gate, an agent 6h behind", 0, olderFacts(blob.Schema, blob.UpdatedAt.Add(-6*time.Hour)), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src := newFakeDBSource() // empty at hello
			timers := newManualTimers()
			srv := timed(t, func(h *tunnel.Hub) *tunnel.Hub {
				return dbHub(tunnel.ScanSettingOn, src)(h).WithDBTimer(timers.timer).
					WithDBSettings(func() tunnel.DBSyncSettings { return tunnel.DBSyncSettings{MinBehind: tc.minBehind} })
			})
			env := srv.NewEnvironment(t, "Production")
			c := enrolScanNode(t, srv, env, "node-a", tc.facts)
			c.AnswerDB(t, tunneltest.DBPeer{})
			helloDone(t, srv, c)
			src.add(blob, blob.Schema)
			srv.Hub.DBPromoted(blob.Schema)
			want := 0
			if tc.offered {
				want = 1
			}
			if got := timers.armed(); got != want {
				t.Errorf("%d offers were queued by the promotion, want %d", got, want)
			}
		})
	}
}
