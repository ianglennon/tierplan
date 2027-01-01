// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout_test

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// stepClock is a clock a test fires by hand. Every timer a loop arms is told on armed, with its length, so a test knows
// that the pass before it is over.
type stepClock struct {
	armed chan time.Duration
	mu    sync.Mutex
	timer chan time.Time
}

func newStepClock() *stepClock { return &stepClock{armed: make(chan time.Duration, 64)} }

func (c *stepClock) Now() time.Time { return t0 }

func (c *stepClock) After(d time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	c.mu.Lock()
	c.timer = ch
	c.mu.Unlock()
	c.armed <- d
	return ch
}

// fire ends the timer armed last.
func (c *stepClock) fire() {
	c.mu.Lock()
	ch := c.timer
	c.mu.Unlock()
	ch <- t0
}

// port is the ingress deployer of a test. facts, when set, answers a read; every read and wake is counted.
type port struct {
	facts        func(context.Context) (rollout.ServiceFacts, error)
	reads, wakes atomic.Int32
}

func (p *port) Facts(ctx context.Context, _ string, _ rollout.Kind) (rollout.ServiceFacts, error) {
	p.reads.Add(1)
	if p.facts == nil {
		return rollout.ServiceFacts{Update: rollout.UpdateNone}, nil
	}
	return p.facts(ctx)
}

func (p *port) Wake(string) { p.wakes.Add(1) }

// The proxy of the test is a swarm's, whose loop has nothing to say.
func (p *port) Standalone(context.Context, string) (bool, error) { return false, nil }

func (p *port) LoopState(context.Context, string, rollout.Kind, time.Time) (rollout.LoopState, error) {
	return rollout.LoopQuiet, nil
}

func (p *port) Deploying(string) (bool, time.Time) { return false, time.Time{} }

func (p *port) VIPVerdict(context.Context, string, time.Time) (rollout.VIPState, error) {
	return rollout.VIPState{}, nil
}

func (p *port) StandaloneImage(context.Context, string, string) (string, string, error) {
	return "", "", nil
}

func (p *port) RollBackStandalone(context.Context, string, string, string) (rollout.Rollback, error) {
	return rollout.RolledBackUnknown, nil
}

// gated makes a read of the port say that it was entered and wait until the test lets it go.
func gated(p *port) (entered chan struct{}, release chan struct{}) {
	entered, release = make(chan struct{}, 64), make(chan struct{})
	p.facts = func(ctx context.Context) (rollout.ServiceFacts, error) {
		entered <- struct{}{}
		select {
		case <-release:
			return rollout.ServiceFacts{Update: rollout.UpdateNone}, nil
		case <-ctx.Done():
			return rollout.ServiceFacts{}, ctx.Err()
		}
	}
	return entered, release
}

// logged collects what a coordinator logs.
type logged struct {
	mu    sync.Mutex
	lines []string
}

func (l *logged) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, string(b))
	return len(b), nil
}

func (l *logged) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

// openRun is a database with a running rollout whose one proxy row is in state.
func openRun(t *testing.T, state rollout.RowState) (*store.Store, *rollout.Store) {
	t.Helper()
	db := storetest.New(t)
	s := rollout.NewStore(db)
	insert(t, s, newRun("run", rollout.RunRunning), rollout.Row{
		EnvID: "env", Kind: rollout.KindProxy, NodeID: "node-1", State: state, ToImage: "proxy:0.5.1",
	})
	return db, s
}

func rowState(t *testing.T, s *rollout.Store) rollout.RowState {
	t.Helper()
	rows, err := s.Rows(testsupport.Context(t), nil, "run")
	if err != nil || len(rows) != 1 {
		t.Fatalf("read the row: %d rows, %v", len(rows), err)
	}
	return rows[0].State
}

// serving is a coordinator whose hosts may connect.
func serving(o rollout.Options) *rollout.Coordinator {
	c := rollout.NewCoordinator(o)
	c.HostsMayConnect()
	return c
}

// running runs c until the test ends, and returns how to stop it and the channel that is closed once Run returned.
func running(t *testing.T, c *rollout.Coordinator) (stop func(), done chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(testsupport.Context(t))
	done = make(chan struct{})
	go func() {
		defer close(done)
		c.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return cancel, done
}

// reads counts the reads of the read pool.
type reads struct {
	sqlc.DBTX
	n atomic.Int32
}

func (r *reads) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	r.n.Add(1)
	return r.DBTX.QueryContext(ctx, q, args...)
}

func (r *reads) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	r.n.Add(1)
	return r.DBTX.QueryRowContext(ctx, q, args...)
}

// TestCoordinatorRuns: one pass per 5 seconds of the injected clock and one for a wake, however many wakes came in during
// a pass; without an open run a pass is one read of the database.
func TestCoordinatorRuns(t *testing.T) {
	t.Run("wakes and the poll", func(t *testing.T) {
		_, s := openRun(t, rollout.StateUpdating)
		p, clock := &port{}, newStepClock()
		entered, release := gated(p)
		c := serving(rollout.Options{Store: s, Ingress: p, Clock: clock})
		running(t, c)
		pass := func(what string) {
			t.Helper()
			testsupport.Await(t, what, entered)
			release <- struct{}{}
		}
		poll := func() {
			t.Helper()
			if d := testsupport.Await(t, "the timer", clock.armed); d != 5*time.Second {
				t.Fatalf("the loop armed %v, want 5s", d)
			}
		}

		testsupport.Await(t, "the pass at the start", entered)
		for range 10 {
			c.Wake() // never blocks
		}
		if n := c.WakesWaiting(); n != 1 {
			t.Fatalf("wakes waiting after ten during a pass = %d, want 1", n)
		}
		release <- struct{}{}
		poll()
		pass("the one pass of the wakes")

		clock.fire()
		pass("the pass of the poll")
		poll()
		if got := p.reads.Load(); got != 3 {
			t.Fatalf("passes = %d, want 3", got)
		}

		c.Wake()
		pass("the pass of one wake")
		clock.fire()
		pass("the next poll")
		poll()
		if got := p.reads.Load(); got != 5 {
			t.Fatalf("passes = %d, want 5", got)
		}
	})

	t.Run("no open run", func(t *testing.T) {
		db := storetest.New(t)
		s := rollout.NewStore(db)
		insert(t, s, newRun("run", rollout.RunSuperseded), rollout.Row{EnvID: "env", Kind: rollout.KindProxy, State: rollout.StateQueued})
		counted := &reads{DBTX: db.Read}
		db.RQ = sqlc.New(counted)
		if err := db.Write.Close(); err != nil { // a pass that opened a transaction would fail
			t.Fatal(err)
		}
		p, clock := &port{}, newStepClock()
		running(t, serving(rollout.Options{Store: s, Ingress: p, Clock: clock}))
		for i := range int32(3) {
			testsupport.Await(t, "the timer", clock.armed)
			if got := counted.n.Load(); got != i+1 {
				t.Fatalf("reads after %d passes = %d, want %d", i+1, got, i+1)
			}
			clock.fire()
		}
		if p.reads.Load() != 0 || p.wakes.Load() != 0 {
			t.Fatalf("a pass without an open run asked the port: %d reads, %d wakes", p.reads.Load(), p.wakes.Load())
		}
	})
}

// TestCoordinatorKeepsGoing: a port that answers an error, or a database that cannot be written, changes no row; it is
// logged once per change of the error, and the next pass goes on.
func TestCoordinatorKeepsGoing(t *testing.T) {
	db, s := openRun(t, rollout.StateQueued)
	var fail atomic.Value
	fail.Store("the manager is gone")
	p, clock, log := &port{}, newStepClock(), &logged{}
	p.facts = func(context.Context) (rollout.ServiceFacts, error) {
		if msg, _ := fail.Load().(string); msg != "" {
			return rollout.ServiceFacts{}, errors.New(msg)
		}
		return rollout.ServiceFacts{Update: rollout.UpdateNone}, nil
	}
	running(t, serving(rollout.Options{
		Store: s, Ingress: p, Clock: clock, Log: slog.New(slog.NewTextHandler(log, nil)),
	}))
	exec := func(q string) {
		t.Helper()
		if _, err := db.Write.ExecContext(testsupport.Context(t), q); err != nil {
			t.Fatal(err)
		}
	}
	// after waits for the pass under way to end and looks at what it left.
	after := func(what string, row rollout.RowState, lines int, last string) {
		t.Helper()
		testsupport.Await(t, "the pass with "+what, clock.armed)
		if got := rowState(t, s); got != row {
			t.Fatalf("%s: the row is %q, want %q", what, got, row)
		}
		got := log.all()
		if len(got) != lines || (lines > 0 && !strings.Contains(got[lines-1], last)) {
			t.Fatalf("%s: logged %q, want %d lines, the last about %q", what, got, lines, last)
		}
	}

	after("a port that fails", rollout.StateQueued, 1, "the manager is gone")
	clock.fire()
	after("the same error again", rollout.StateQueued, 1, "the manager is gone")
	fail.Store("the tunnel closed")
	clock.fire()
	after("another error", rollout.StateQueued, 2, "the tunnel closed")

	fail.Store("")
	exec(`CREATE TRIGGER nowrite BEFORE UPDATE ON rollout_components BEGIN SELECT RAISE(ABORT, 'the disk is full'); END`)
	clock.fire()
	after("a database that cannot be written", rollout.StateQueued, 3, "the disk is full")
	if p.wakes.Load() != 0 {
		t.Fatal("the port was woken for a transition that was not written")
	}
	exec(`DROP TRIGGER nowrite`)
	clock.fire()
	after("all well again", rollout.StateUpdating, 3, "the disk is full")
	if p.wakes.Load() != 1 {
		t.Fatalf("wakes = %d, want 1", p.wakes.Load())
	}

	fail.Store("the tunnel closed")
	clock.fire()
	after("an error that comes back", rollout.StateUpdating, 4, "the tunnel closed")
}

// TestCoordinatorStops: Run returns when its context ends, between passes and in the middle of a port's call, and leaves
// no goroutine.
func TestCoordinatorStops(t *testing.T) {
	leftBehind := func() {
		t.Helper()
		buf := make([]byte, 1<<20)
		if stacks := string(buf[:runtime.Stack(buf, true)]); strings.Contains(stacks, "rollout.(*Coordinator)") {
			t.Fatalf("a goroutine of the coordinator is left:\n%s", stacks)
		}
	}

	t.Run("between passes", func(t *testing.T) {
		_, s := openRun(t, rollout.StateUpdating)
		clock := newStepClock()
		stop, done := running(t, serving(rollout.Options{Store: s, Ingress: &port{}, Clock: clock}))
		testsupport.Await(t, "the timer", clock.armed)
		stop()
		testsupport.Await(t, "Run to return", done)
		leftBehind()
	})

	t.Run("in the middle of a port's call", func(t *testing.T) {
		_, s := openRun(t, rollout.StateQueued)
		p, log := &port{}, &logged{}
		entered, _ := gated(p)
		stop, done := running(t, serving(rollout.Options{
			Store: s, Ingress: p, Clock: newStepClock(), Log: slog.New(slog.NewTextHandler(log, nil)),
		}))
		testsupport.Await(t, "the port's call", entered)
		stop()
		testsupport.Await(t, "Run to return", done)
		leftBehind()
		if got := rowState(t, s); got != rollout.StateQueued {
			t.Errorf("the row is %q, want it queued", got)
		}
		if got := log.all(); len(got) != 0 {
			t.Errorf("stopping was logged: %q", got)
		}
	})
}
