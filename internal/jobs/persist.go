// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package jobs

import (
	"context"
	"log/slog"
	"time"
)

// Persister keeps the jobs of a hub beyond the process: one write when a job starts and one when it ends, and none for what
// happens in between, its progress, items and output (D-01). Both are given a copy of the job, which holds its Meta: an
// implementation stores only what a reader of the job may see, and what decides who that reader may be (D-02).
//
// Both are called without the hub's lock, so they may call the hub. Started is called before the run begins, on the goroutine
// that called Start. Ended is called afterwards on a goroutine of the hub's, one job at a time, in the order the jobs ended.
type Persister interface {
	Started(ctx context.Context, job Job) error
	Ended(ctx context.Context, job Job) error
}

const (
	// persistTimeout bounds one call of the Persister.
	persistTimeout = 5 * time.Second
	// drainTimeout is the longest Close waits for the ends still to be written, once every run has returned.
	drainTimeout = 5 * time.Second
)

// endWrite is the end of one job, waiting to be written.
type endWrite struct {
	e *entry
	// job is the copy taken as the job ended.
	job Job
}

// recordStart writes the start of a job. A job whose start cannot be written runs all the same.
func (h *Hub) recordStart(job Job) {
	if h.opt.Store == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), persistTimeout)
	defer cancel()
	if err := h.opt.Store.Started(ctx, job); err != nil {
		slog.Error("could not record the start of a job", "job", job.ID, "kind", job.Kind, "error", err)
	}
}

// queueEndLocked puts the end of a job on the queue of the writer, which it starts when none is at work. No I/O happens here:
// the caller holds the hub's lock, and may be a run that holds locks of its own.
func (h *Hub) queueEndLocked(e *entry) {
	if h.opt.Store == nil {
		return
	}
	e.unwritten = true
	h.ends = append(h.ends, endWrite{e: e, job: copyJob(e.job)})
	if h.written == nil {
		h.written = make(chan struct{})
		go h.writeEnds()
	}
}

// writeEnds writes the queued ends one after the other, and returns when the queue is empty. A job whose end could not be
// written stays in the hub, which goes on answering for it.
func (h *Hub) writeEnds() {
	for {
		h.mu.Lock()
		if len(h.ends) == 0 {
			close(h.written)
			h.written = nil
			h.mu.Unlock()
			return
		}
		next := h.ends[0]
		h.ends[0] = endWrite{}
		h.ends = h.ends[1:]
		h.mu.Unlock()

		if h.writeEnd(next.job) {
			h.mu.Lock()
			next.e.unwritten = false
			h.mu.Unlock()
		}
	}
}

func (h *Hub) writeEnd(job Job) bool {
	ctx, cancel := context.WithTimeout(context.Background(), persistTimeout)
	defer cancel()
	if err := h.opt.Store.Ended(ctx, job); err != nil {
		slog.Error("could not record the end of a job", "job", job.ID, "kind", job.Kind, "error", err)
		return false
	}
	return true
}

// drainEnds waits for the writer to empty its queue, for at most drainTimeout.
func (h *Hub) drainEnds() {
	h.mu.Lock()
	written := h.written
	h.mu.Unlock()
	if written == nil {
		return
	}
	select {
	case <-written:
	case <-time.After(drainTimeout):
		slog.Error("closing before the end of every job was recorded")
	}
}
