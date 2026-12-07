// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"log/slog"
	"time"

	"github.com/ianglennon/tierplan/internal/stackops"
)

// What the sweep of the scan results keeps (D-25). A result is stamped last seen whenever a pass of an environment
// finds a node holding its content, so one that no node has held for 30 days describes an image nobody runs.
const (
	// DefaultGCEvery is how often the results are swept.
	DefaultGCEvery = 24 * time.Hour
	// DefaultUnseen is how long a result, alias or backoff row may go unseen before the sweep deletes it.
	DefaultUnseen = 30 * 24 * time.Hour
)

// GCDeps are what RunGC works with. A zero field takes its default.
type GCDeps struct {
	Store *Store
	// Clock is the time the sweep's timer and its judgement of age run on. Nil is the wall clock.
	Clock stackops.Clock
	// Every is the period of the sweep (24 hours).
	Every time.Duration
	// Unseen is how long a row may go unseen (30 days).
	Unseen time.Duration
	// Log receives a sweep that failed. Nil means slog.Default().
	Log *slog.Logger
	// Swept, when set, is told what each successful sweep deleted. A test waits on it instead of on a length of time.
	Swept func(GCCounts)
}

func (d GCDeps) withDefaults() GCDeps {
	if d.Clock == nil {
		d.Clock = stackops.RealClock()
	}
	if d.Every <= 0 {
		d.Every = DefaultGCEvery
	}
	if d.Unseen <= 0 {
		d.Unseen = DefaultUnseen
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	return d
}

// RunGC sweeps once and then every d.Every until ctx ends. A sweep deletes the results, aliases and backoff rows
// whose last_seen_at is more than d.Unseen before the clock's now, and with each result its findings and inventory
// (D-25). A sweep that fails is logged, and the next one runs at its time.
func RunGC(ctx context.Context, d GCDeps) {
	d = d.withDefaults()
	for {
		counts, err := d.Store.GC(ctx, d.Clock.Now().Add(-d.Unseen))
		switch {
		case err != nil:
			if ctx.Err() == nil {
				d.Log.Error("the scan results could not be swept", "error", err)
			}
		case d.Swept != nil:
			d.Swept(counts)
		}
		select {
		case <-ctx.Done():
			return
		case <-d.Clock.After(d.Every):
		}
	}
}
