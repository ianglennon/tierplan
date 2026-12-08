// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// holderFeed is the event feed of a HolderWatch test: every Subscribe is announced on calls, every cancel on
// cancelled, and each subscription's backlog and channel come from plan (by environment and call number) or, by
// default, an empty backlog and a channel the test owns (live).
type holderFeed struct {
	mu        sync.Mutex
	n         map[string]int
	live      map[string]chan dockerx.EventRow
	plan      func(envID string, call int) (backlog []dockerx.EventRow, ch chan dockerx.EventRow)
	calls     chan string
	cancelled chan string
}

func newHolderFeed() *holderFeed {
	return &holderFeed{
		n: map[string]int{}, live: map[string]chan dockerx.EventRow{},
		calls: make(chan string, 64), cancelled: make(chan string, 64),
	}
}

func (f *holderFeed) subscribe(_ context.Context, envID string) ([]dockerx.EventRow, <-chan dockerx.EventRow, func()) {
	f.mu.Lock()
	call := f.n[envID]
	f.n[envID]++
	var backlog []dockerx.EventRow
	var ch chan dockerx.EventRow
	if f.plan != nil {
		backlog, ch = f.plan(envID, call)
	}
	if ch == nil {
		ch = make(chan dockerx.EventRow, 64)
	}
	f.live[envID] = ch
	f.mu.Unlock()
	f.calls <- envID
	return backlog, ch, func() { f.cancelled <- envID }
}

// send puts a row on the environment's current live channel.
func (f *holderFeed) send(envID string, row dockerx.EventRow) {
	f.mu.Lock()
	ch := f.live[envID]
	f.mu.Unlock()
	ch <- row
}

// kickLog records every Kick and announces it.
type kickLog struct {
	mu    sync.Mutex
	all   []string
	kicks chan string
}

func newKickLog() *kickLog { return &kickLog{kicks: make(chan string, 256)} }

func (k *kickLog) kick(envID string) {
	k.mu.Lock()
	k.all = append(k.all, envID)
	k.mu.Unlock()
	k.kicks <- envID
}

func (k *kickLog) count() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.all)
}

func evRow(t int64, typ, action string) dockerx.EventRow {
	return dockerx.EventRow{TimeNano: t, Type: typ, Action: action}
}

// startHolderWatch runs a watch over the feed and stops it when the test ends.
func startHolderWatch(t *testing.T, f *holderFeed, k *kickLog, clk *testClock) (*HolderWatch, func()) {
	t.Helper()
	w := &HolderWatch{Subscribe: f.subscribe, Kick: k.kick, Clock: clk}
	ctx, cancel := context.WithCancel(testsupport.Context(t))
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx) }()
	stop := func() {
		cancel()
		testsupport.Await(t, "Run to return", done)
	}
	t.Cleanup(func() { cancel(); <-done })
	return w, stop
}

var holderT0 = time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)

func TestHolderWatchKicksOnImageDelete(t *testing.T) {
	t.Parallel()
	f, k := newHolderFeed(), newKickLog()
	w, _ := startHolderWatch(t, f, k, newTestClock(holderT0))
	w.EnvStarted("e1")
	testsupport.Await(t, "the subscription of e1", f.calls)
	f.send("e1", evRow(1, "image", "delete"))
	if got := testsupport.Await(t, "a kick", k.kicks); got != "e1" {
		t.Fatalf("kicked %q, want e1", got)
	}
	if n := k.count(); n != 1 {
		t.Errorf("kicks = %d, want 1", n)
	}
}

// holderEventTable is every event the watch has an opinion about; want is whether it kicks.
func holderEventTable() []struct {
	name string
	row  dockerx.EventRow
	want bool
} {
	inv := func(typ, action string) dockerx.EventRow {
		r := evRow(1, typ, action)
		r.InvalidateOnly = true
		return r
	}
	type tc = struct {
		name string
		row  dockerx.EventRow
		want bool
	}
	var out []tc
	add := func(typ string, want bool, actions ...string) {
		for _, a := range actions {
			out = append(out, tc{typ + " " + a, evRow(1, typ, a), want})
		}
	}
	add("image", true, "pull", "tag", "untag", "delete", "load", "import")
	add("node", true, "create", "remove")
	add("container", true, "create", "destroy")
	add("service", true, "create", "update", "remove")
	add("container", false, "start", "die", "stop", "kill", "update", "rename")
	add("network", false, "connect")
	add("volume", false, "create")
	add("secret", false, "create")
	add("config", false, "create")
	add("image", false, "push", "save")
	add("node", false, "update")
	out = append(out,
		tc{"image delete invalidate-only", inv("image", "delete"), false},
		tc{"container destroy invalidate-only", inv("container", "destroy"), false},
	)
	return out
}

func TestIsHolderEvent(t *testing.T) {
	t.Parallel()
	for _, c := range holderEventTable() {
		if got := isHolderEvent(c.row); got != c.want {
			t.Errorf("isHolderEvent(%s) = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestHolderWatchKicksOnHolderEvents(t *testing.T) {
	t.Parallel()
	f, k := newHolderFeed(), newKickLog()
	w, _ := startHolderWatch(t, f, k, newTestClock(holderT0))
	w.EnvStarted("e1")
	testsupport.Await(t, "the subscription of e1", f.calls)

	table := holderEventTable()
	for _, c := range table {
		if !c.want {
			f.send("e1", c.row)
		}
	}
	// Rows are handled in order, so a kick for an earlier row would be counted before this one.
	f.send("e1", evRow(2, "image", "untag"))
	testsupport.Await(t, "the kick of the untag row", k.kicks)
	if n := k.count(); n != 1 {
		t.Fatalf("kicks after the non-holder rows and one untag = %d, want 1", n)
	}
	want := 1
	for _, c := range table {
		if !c.want || c.name == "image untag" {
			continue
		}
		f.send("e1", c.row)
		testsupport.Await(t, "the kick of "+c.name, k.kicks)
		want++
		if n := k.count(); n != want {
			t.Fatalf("kicks after %s = %d, want %d", c.name, n, want)
		}
	}
}

func TestHolderWatchResubscribeBacklog(t *testing.T) {
	t.Parallel()
	clk := newTestClock(holderT0)
	f, k := newHolderFeed(), newKickLog()
	first := make(chan dockerx.EventRow, 4)
	second := make(chan dockerx.EventRow, 4)
	f.plan = func(_ string, call int) ([]dockerx.EventRow, chan dockerx.EventRow) {
		switch call {
		case 0:
			return nil, first
		case 1:
			return []dockerx.EventRow{evRow(5, "image", "delete")}, second
		case 2:
			return []dockerx.EventRow{evRow(5, "image", "delete"), evRow(6, "container", "start")}, nil
		}
		return nil, nil
	}
	w, _ := startHolderWatch(t, f, k, clk)
	w.EnvStarted("e1")
	testsupport.Await(t, "the first subscription", f.calls)
	// A row the watch handled before the feed ended.
	first <- evRow(3, "container", "start")
	close(first)
	testsupport.Await(t, "the first subscription to be cancelled", f.cancelled)
	clk.Tick(t, holderWatchResubscribeStart)
	testsupport.Await(t, "the second subscription", f.calls)
	testsupport.Await(t, "the kick of the newer delete in the backlog", k.kicks)

	close(second)
	testsupport.Await(t, "the second subscription to be cancelled", f.cancelled)
	// The backlog delivered a row, so the wait starts again at its first step.
	clk.Tick(t, holderWatchResubscribeStart)
	testsupport.Await(t, "the third subscription", f.calls)
	// Its backlog holds the same delete and a container start: nothing new to kick for. A live pull proves it.
	f.send("e1", evRow(7, "image", "pull"))
	testsupport.Await(t, "the kick of the live pull", k.kicks)
	if n := k.count(); n != 2 {
		t.Errorf("kicks = %d, want 2 (one for the new backlog delete, one for the live pull)", n)
	}
}

func TestHolderWatchOfflineNeverKicks(t *testing.T) {
	t.Parallel()
	clk := newTestClock(holderT0)
	f, k := newHolderFeed(), newKickLog()
	f.plan = func(string, int) ([]dockerx.EventRow, chan dockerx.EventRow) {
		ch := make(chan dockerx.EventRow)
		close(ch)
		return nil, ch
	}
	w, _ := startHolderWatch(t, f, k, clk)
	w.EnvStarted("e1")
	testsupport.Await(t, "the first subscription", f.calls)
	for _, step := range []time.Duration{1, 2, 4, 8, 16, 30, 30} {
		// Advancing by less than the step would leave the timer unfired, so a wrong backoff would hang here.
		before := clk.Now()
		clk.Tick(t, step*time.Second)
		testsupport.Await(t, "the next subscription", f.calls)
		if got := clk.Now().Sub(before); got != step*time.Second {
			t.Fatalf("clock moved %v, want %v", got, step*time.Second)
		}
	}
	if n := k.count(); n != 0 {
		t.Errorf("kicks = %d, want 0", n)
	}
}

func TestHolderWatchFollowsEnvironments(t *testing.T) {
	t.Parallel()
	f, k := newHolderFeed(), newKickLog()
	w := &HolderWatch{Subscribe: f.subscribe, Kick: k.kick, Clock: newTestClock(holderT0)}
	w.EnvStarted("e1") // before Run
	w.EnvStarted("e1")

	ctx, cancel := context.WithCancel(testsupport.Context(t))
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })

	if got := testsupport.Await(t, "the subscription of e1", f.calls); got != "e1" {
		t.Fatalf("subscribed %q, want e1", got)
	}
	w.EnvStarted("e1") // already followed
	w.EnvStarted("e2")
	if got := testsupport.Await(t, "the subscription of e2", f.calls); got != "e2" {
		t.Fatalf("subscribed %q, want e2", got)
	}
	w.EnvStarted("e3")
	testsupport.Await(t, "the subscription of e3", f.calls)

	w.mu.Lock()
	followed := len(w.workers)
	w.mu.Unlock()
	if followed != 3 {
		t.Fatalf("followed environments = %d, want 3", followed)
	}

	w.EnvStopped("e1")
	if got := testsupport.Await(t, "the cancel of e1", f.cancelled); got != "e1" {
		t.Fatalf("cancelled %q, want e1", got)
	}

	cancel()
	testsupport.Await(t, "Run to return", done)
	got := map[string]bool{}
	for range 2 {
		got[testsupport.Await(t, "a cancel at the end of Run", f.cancelled)] = true
	}
	if !got["e2"] || !got["e3"] {
		t.Errorf("cancelled at the end = %v, want e2 and e3", got)
	}
	for id, n := range f.n {
		if n != 1 {
			t.Errorf("%s subscribed %d times, want 1", id, n)
		}
	}
	// After Run ended, an announcement does nothing.
	w.EnvStarted("e4")
	if _, ok := f.n["e4"]; ok {
		t.Error("an environment announced after Run ended was subscribed")
	}
}

func TestHolderWatchNilSubscribeFollowsNothing(t *testing.T) {
	t.Parallel()
	k := newKickLog()
	w := &HolderWatch{Kick: k.kick, Clock: newTestClock(holderT0)}
	w.EnvStarted("e1")
	ctx, cancel := context.WithCancel(testsupport.Context(t))
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx) }()
	w.EnvStarted("e2")
	cancel()
	testsupport.Await(t, "Run to return", done)
	if n := k.count(); n != 0 {
		t.Errorf("kicks = %d, want 0", n)
	}
}
