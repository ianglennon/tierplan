// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package tunnel

import (
	"context"
	"time"

	"github.com/ianglennon/tierplan/proto/dbwire"
)

// FirstFrameTimeout is the shipped default for how long an agent has to answer the
// challenge, for the black-box tests to pin to its documented 3 s.
const FirstFrameTimeout = firstFrameTimeout

// FirstFrame reports the first-frame deadline this hub applies, so a test can read
// what WithFirstFrameTimeout did without waiting for the deadline to pass.
func (h *Hub) FirstFrame() time.Duration { return h.firstFrame }

// ClassifyStreamRequest exposes startsStreamRequest to the black-box tests, naming the
// kind it found.
func ClassifyStreamRequest(p []byte) (kind string, ok bool) {
	k, ok := startsStreamRequest(p)
	switch k {
	case streamEvents:
		return "events", ok
	case streamLogs:
		return "logs", ok
	case streamExec:
		return "exec", ok
	}
	return "other", ok
}

// DialHostOf exposes dialHost to the black-box tests.
func DialHostOf(aud string) string { return dialHost(aud) }

// SetScanIdleGap sets how long a scan stream may stay silent on sessions this hub
// accepts from now on, so a test need not wait the shipped minute.
func (h *Hub) SetScanIdleGap(d time.Duration) *Hub {
	h.scanIdleGap = d
	return h
}

// OnScanReconcile sets a hook that hears each hello reconcile's decision: the agent
// and whether a ScanOff was sent. It runs on the control-stream goroutine, before
// the send is started.
func (h *Hub) OnScanReconcile(f func(agentID string, send bool)) *Hub {
	h.onScanReconcile = f
	return h
}

// AcquireInteractive and ReleaseInteractive take and give back one of the session's
// interactive slots, as a shell or a log follow does.
func (s *Session) AcquireInteractive() bool { return s.acquireInteractive() }
func (s *Session) ReleaseInteractive()      { s.releaseInteractive() }

// unpaced lets every byte through at once and in whole chunks.
type unpaced struct{}

func (unpaced) piece() int                      { return dbwire.MaxChunkBytes }
func (unpaced) wait(context.Context, int) error { return nil }

// UnpacedDB makes the DB transfers of this hub run without a pacer, so a stream test
// neither pings the agent nor waits on the clock.
func (h *Hub) UnpacedDB() *Hub {
	h.dbPacer = func(*Session) dbPace { return unpaced{} }
	return h
}

// DBServerActive is how many DB transfers hold a place in the whole server now, and the
// most that have held one at once.
func (h *Hub) DBServerActive() (now, most int) {
	h.dbsMu.Lock()
	defer h.dbsMu.Unlock()
	return h.dbsRunning, h.dbsMax
}

// gated is a pacer that lets every byte through in whole chunks but calls gate before
// each piece, so a test can stop a transfer between two writes.
type gated struct{ gate func() }

func (gated) piece() int { return dbwire.MaxChunkBytes }
func (g gated) wait(ctx context.Context, _ int) error {
	g.gate()
	return ctx.Err()
}

// GatedDB makes the DB transfers of this hub call gate before each piece they write.
func (h *Hub) GatedDB(gate func()) *Hub {
	h.dbPacer = func(*Session) dbPace { return gated{gate: gate} }
	return h
}

// InventoryBudget exposes inventoryBudget to the black-box tests.
func InventoryBudget(size int64, gap time.Duration) time.Duration {
	return inventoryBudget(size, gap)
}

// InventoryMinChunk is the smallest chunk that does not end an inventory.
const InventoryMinChunk = inventoryMinChunk
