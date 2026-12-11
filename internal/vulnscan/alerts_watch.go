// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/stackops"
)

// The wait before a worker asks for its environment's events again after the feed ended: it doubles up to the maximum,
// and starts again once a subscription delivers a row.
const (
	holderWatchResubscribeStart = time.Second
	holderWatchResubscribeMax   = 30 * time.Second
)

// The event types and actions that can change what an environment holds or which of its held images are in use.
const (
	holderEventImage     = "image"
	holderEventNode      = "node"
	holderEventContainer = "container"
	holderEventService   = "service"
)

var holderActions = map[string]map[string]bool{
	holderEventImage: {
		"pull": true, "tag": true, "untag": true, "delete": true, "load": true, "import": true,
	},
	// A node's update is how a swarm node comes back (its state goes from down to ready) or drains, and what it holds
	// changes with it. The event feed drops state.old and state.new (dockerx keptAttributes), so the watch cannot tell a
	// return from a label edit: every node update kicks, and the reconciler's 30 s coalesce absorbs the extras (D-16).
	holderEventNode:      {"create": true, "update": true, "remove": true},
	holderEventContainer: {"create": true, "destroy": true},
	holderEventService:   {"create": true, "update": true, "remove": true},
}

// HolderWatch follows the merged Docker event feed of every monitored environment and kicks the ledger reconciler when
// an event can change what the environment holds (D-16). It exists because an image that leaves an environment must be
// reconciled before it can come back: if the return (a rollback) came first, the image's identity would never have
// gone inactive and the return would not be raised as a new crossing.
//
// Handling an event is a filter and a call to Kick, which only records pending work and never blocks, so the watch
// never falls behind the feed and needs no debounce of its own: the reconciler coalesces kicks over 30 seconds, so a
// crash-looping service's burst of container create and destroy events is one reconcile of the environment per window.
type HolderWatch struct {
	// Subscribe opens the merged events of an environment, as Aggregator.EventRows does: the backlog oldest first, and
	// a channel that is closed when the feed ends or the subscriber falls behind. Nil follows nothing.
	Subscribe func(ctx context.Context, envID string) (backlog []dockerx.EventRow, ch <-chan dockerx.EventRow, cancel func())
	// Kick asks for a reconcile of the environment. It must not block.
	Kick func(envID string)
	// Clock is the time the resubscription wait runs on. Nil is the wall clock.
	Clock stackops.Clock
	// Log receives what the watch could not do. Nil means slog.Default().
	Log *slog.Logger

	mu      sync.Mutex
	ctx     context.Context
	ended   bool
	workers map[string]*holderWorker
	// early are the environments announced before Run.
	early []string
	wg    sync.WaitGroup
}

type holderWorker struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (w *HolderWatch) clock() stackops.Clock {
	if w.Clock == nil {
		return stackops.RealClock()
	}
	return w.Clock
}

func (w *HolderWatch) log() *slog.Logger {
	if w.Log == nil {
		return slog.Default()
	}
	return w.Log
}

// Run lets the watch follow environments until ctx ends. The environments announced before it are subscribed now. It
// returns once every subscription is cancelled and every worker has ended.
func (w *HolderWatch) Run(ctx context.Context) {
	w.mu.Lock()
	if w.ctx != nil || w.ended {
		w.mu.Unlock()
		return
	}
	w.ctx = ctx
	early := w.early
	w.early = nil
	w.mu.Unlock()
	for _, id := range early {
		w.EnvStarted(id)
	}
	<-ctx.Done()
	w.mu.Lock()
	w.ended = true
	workers := w.workers
	w.workers = nil
	w.mu.Unlock()
	for _, wk := range workers {
		wk.cancel()
	}
	w.wg.Wait()
}

// EnvStarted begins following an environment that is now monitored. Before Run it is remembered; it does nothing for
// an environment that is already followed, after Run ended, or when Subscribe is nil.
func (w *HolderWatch) EnvStarted(envID string) {
	if w.Subscribe == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ended {
		return
	}
	if w.ctx == nil {
		if !slices.Contains(w.early, envID) {
			w.early = append(w.early, envID)
		}
		return
	}
	if _, ok := w.workers[envID]; ok {
		return
	}
	if w.workers == nil {
		w.workers = map[string]*holderWorker{}
	}
	ctx, cancel := context.WithCancel(w.ctx)
	wk := &holderWorker{cancel: cancel, done: make(chan struct{})}
	w.workers[envID] = wk
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		defer close(wk.done)
		w.follow(ctx, envID)
	}()
}

// EnvStopped stops following an environment that is no longer monitored, and waits for its worker.
func (w *HolderWatch) EnvStopped(envID string) {
	w.mu.Lock()
	wk := w.workers[envID]
	delete(w.workers, envID)
	w.early = slices.DeleteFunc(w.early, func(id string) bool { return id == envID })
	w.mu.Unlock()
	if wk != nil {
		wk.cancel()
		<-wk.done
	}
}

// follow is the worker of one environment. It subscribes, kicks for the events it reads, and when the feed ends asks
// again after a backoff. Events between two subscriptions are lost, so every subscription's backlog is read for a
// holder event newer than the newest one handled.
func (w *HolderWatch) follow(ctx context.Context, envID string) {
	var (
		last    int64
		backoff = holderWatchResubscribeStart
	)
	for {
		backlog, ch, cancel := w.Subscribe(ctx, envID)
		if cancel == nil {
			cancel = func() {}
		}
		kick := false
		for _, ev := range backlog {
			if ev.TimeNano > last {
				if isHolderEvent(ev) {
					kick = true
				}
			}
		}
		for _, ev := range backlog {
			last = max(last, ev.TimeNano)
		}
		if len(backlog) > 0 {
			backoff = holderWatchResubscribeStart
		}
		if kick {
			w.Kick(envID)
		}
	read:
		for ch != nil {
			select {
			case <-ctx.Done():
				cancel()
				return
			case ev, ok := <-ch:
				if !ok {
					break read
				}
				backoff = holderWatchResubscribeStart
				last = max(last, ev.TimeNano)
				if isHolderEvent(ev) {
					w.Kick(envID)
				}
			}
		}
		cancel()
		w.log().Debug("the holder watch's event feed ended; asking again", "environment", envID, "after", backoff)
		select {
		case <-ctx.Done():
			return
		case <-w.clock().After(backoff):
		}
		backoff = min(backoff*2, holderWatchResubscribeMax)
	}
}

// isHolderEvent reports whether an event can change what an environment holds or which of its held images are in
// use. Image and node events change which images the environment holds. Container create and destroy and service
// create, update and remove change which held images are in use (32 D-06: a container in any state but dead, a
// service's running task), which the holder facts carry (Holder.Used and Holder.Containers, plan 33-06); destroy is
// the event that ends a container's use of an image, so they kick as well. The other container actions (start, die,
// stop, kill, update, rename) leave a container using its image and would only add restart churn, so they do not.
// A node that still lists an image keeps it held for the ledger (plan 33-12 Held), so after a container destroy the
// image's own delete is what ends its hold, and both kick. A row marked InvalidateOnly never does.
func isHolderEvent(ev dockerx.EventRow) bool {
	if ev.InvalidateOnly {
		return false
	}
	return holderActions[ev.Type][ev.Action]
}
