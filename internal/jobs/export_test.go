// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package jobs

import (
	"log/slog"
	"time"
)

// EndsWritten is closed once the writer has emptied its queue or given up, on a hub that goes on running or has closed.
func (h *Hub) EndsWritten() <-chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.written != nil {
		return h.written
	}
	done := make(chan struct{})
	close(done)
	return done
}

// SetAfter replaces the timer of the writer's waits and of Close's limit on the drain. Call it before the first job ends.
func (h *Hub) SetAfter(after func(time.Duration) <-chan time.Time) { h.after = after }

// SetLogger replaces the logger of the writer. Call it before the first job ends.
func (h *Hub) SetLogger(l *slog.Logger) { h.logger = l }

// SetStartTimeout replaces the bound of the write of a job's start. Call it before the first job starts.
func (h *Hub) SetStartTimeout(d time.Duration) { h.startTimeout = d }
