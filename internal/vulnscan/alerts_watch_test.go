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
