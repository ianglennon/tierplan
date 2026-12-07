// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// gcFix is a store and a sweep that share one fake clock, so a row's age is what the test says it is.
type gcFix struct {
	t     *testing.T
	clk   *testClock
	store *Store
	swept chan GCCounts
}

func newGCFix(t *testing.T) *gcFix {
	t.Helper()
	clk := newTestClock(storeT0)
	return &gcFix{t: t, clk: clk, store: NewStore(storetest.New(t), clk.Now), swept: make(chan GCCounts, 16)}
}

// run starts the sweep until the test ends.
func (f *gcFix) run(log *slog.Logger) {
	f.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunGC(ctx, GCDeps{Store: f.store, Clock: f.clk, Log: log, Swept: func(c GCCounts) { f.swept <- c }})
	}()
	f.t.Cleanup(func() {
		cancel()
		testsupport.Await(f.t, "the sweep to stop", done)
	})
}

// seed stores a result of key n with two findings, an inventory and an alias, at the clock's time, and a failure row
// named for it.
func (f *gcFix) seed(n int) Key {
	f.t.Helper()
	ctx := testsupport.Context(f.t)
	k := storeKey(n)
	in := saveInput(k, ScopeShared, f.clk.Now(), testFinding("CVE-1"), testFinding("CVE-2"))
	in.Inventory = []byte("inv")
	in.Aliases = []Alias{{Scope: ScopeShared, InspectID: fmt.Sprintf("inspect-%d", n), Platform: k.Platform}}
	if err := f.store.Save(ctx, in); err != nil {
		f.t.Fatal(err)
	}
	fail := Failure{Scope: ScopeShared, InspectID: fmt.Sprintf("failing-%d", n), Platform: k.Platform, Code: "timeout", At: f.clk.Now()}
	if err := f.store.RecordFailure(ctx, fail); err != nil {
		f.t.Fatal(err)
	}
	return k
}

func (f *gcFix) has(k Key) bool {
	f.t.Helper()
	_, ok, err := f.store.ResultFor(testsupport.Context(f.t), k, ScopeShared)
	if err != nil {
		f.t.Fatal(err)
	}
	return ok
}

func (f *gcFix) orphans() int {
	f.t.Helper()
	var n int
	err := f.store.St.Read.QueryRow(`SELECT (SELECT COUNT(*) FROM vuln_findings WHERE result_id NOT IN (SELECT id FROM vuln_results))
		+ (SELECT COUNT(*) FROM vuln_inventories WHERE result_id NOT IN (SELECT id FROM vuln_results))`).Scan(&n)
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

func TestGC(t *testing.T) {
	f := newGCFix(t)
	older := f.seed(1) // seen at T0
	f.clk.Advance(2 * time.Second)
	younger := f.seed(2) // seen at T0 + 2 s
	// The sweep runs at T0 + 30 days + 1 s: the first is 30 days and 1 s old, the second 30 days minus 1 s.
	f.clk.Advance(DefaultUnseen + time.Second - 2*time.Second)
	f.run(nil)

	got := testsupport.Await(t, "the first sweep", f.swept)
	want := GCCounts{Results: 1, Findings: 2, Inventories: 1, Aliases: 1, Failures: 1}
	if got != want {
		t.Errorf("the first sweep removed %+v, want %+v", got, want)
	}
	if f.has(older) {
		t.Error("a result last seen 30 days and 1 s ago survived the sweep")
	}
	if !f.has(younger) {
		t.Error("a result last seen 30 days minus 1 s ago was deleted")
	}
	if n := f.orphans(); n != 0 {
		t.Errorf("%d findings or inventories were left behind by the deleted result", n)
	}
	var aliases, failures int
	if err := f.store.St.Read.QueryRow(`SELECT (SELECT COUNT(*) FROM vuln_aliases), (SELECT COUNT(*) FROM vuln_failures)`).Scan(&aliases, &failures); err != nil {
		t.Fatal(err)
	}
	if aliases != 1 || failures != 1 {
		t.Errorf("aliases %d and failures %d are left, want the younger result's one each", aliases, failures)
	}
}

func TestGCEvery(t *testing.T) {
	f := newGCFix(t)
	k := f.seed(1)
	f.clk.Advance(DefaultUnseen - time.Second) // 30 days minus 1 s old when the first sweep runs
	f.run(nil)

	if got := testsupport.Await(t, "the first sweep", f.swept); got != (GCCounts{}) {
		t.Fatalf("the first sweep removed %+v, want nothing", got)
	}
	if !f.has(k) {
		t.Fatal("the result was deleted before it was 30 days old")
	}

	// 24 hours on, one more sweep runs, and the result is now past the 30 days.
	f.clk.Tick(t, DefaultGCEvery)
	got := testsupport.Await(t, "the second sweep", f.swept)
	if want := (GCCounts{Results: 1, Findings: 2, Inventories: 1, Aliases: 1, Failures: 1}); got != want {
		t.Errorf("the second sweep removed %+v, want %+v", got, want)
	}
	if f.has(k) {
		t.Error("the result is still there after the second sweep")
	}
	// Nothing runs between ticks: the clock has not moved, so there is no third sweep.
	select {
	case c := <-f.swept:
		t.Errorf("a third sweep ran with no tick: %+v", c)
	default:
	}
}

func TestGCEmpty(t *testing.T) {
	f := newGCFix(t)
	f.run(nil)
	if got := testsupport.Await(t, "the sweep of an empty database", f.swept); got != (GCCounts{}) {
		t.Errorf("an empty database swept %+v, want nothing", got)
	}
}

func TestGCDefaults(t *testing.T) {
	if DefaultGCEvery != 24*time.Hour || DefaultUnseen != 30*24*time.Hour {
		t.Errorf("defaults are %v and %v, want 24h and 30 days", DefaultGCEvery, DefaultUnseen)
	}
	d := GCDeps{}.withDefaults()
	if d.Every != DefaultGCEvery || d.Unseen != DefaultUnseen || d.Clock == nil || d.Log == nil {
		t.Errorf("withDefaults = %+v", d)
	}
}

// logCatcher is a slog handler that sends each message to a channel.
type logCatcher struct {
	out chan string
}

func (l *logCatcher) Enabled(context.Context, slog.Level) bool { return true }
func (l *logCatcher) Handle(_ context.Context, r slog.Record) error {
	l.out <- r.Message
	return nil
}
func (l *logCatcher) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *logCatcher) WithGroup(string) slog.Handler      { return l }

// A sweep that fails is logged and the next one runs; it does not tell Swept.
func TestGCErrorIsLoggedAndTheLoopContinues(t *testing.T) {
	f := newGCFix(t)
	msgs := &logCatcher{out: make(chan string, 8)}
	// Closing the writer makes every sweep fail.
	if err := f.store.St.Write.Close(); err != nil {
		t.Fatal(err)
	}
	f.run(slog.New(msgs))

	for i := 0; i < 2; i++ {
		if got := testsupport.Await(t, "the failed sweep to be logged", msgs.out); !strings.Contains(got, "the scan results could not be swept") {
			t.Fatalf("logged %q", got)
		}
		if i == 0 {
			f.clk.Tick(t, DefaultGCEvery)
		}
	}
	select {
	case c := <-f.swept:
		t.Errorf("a failed sweep told Swept: %+v", c)
	default:
	}
}
