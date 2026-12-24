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
// that started the job; its context has the values of the one given to StartFor, so the Request is in it when there is one,
// and a deadline of its own. An error from Started refuses a start that carries a Request, so it should leave nothing
// written. When that Request has a Key, Started writes the key with the job, both or neither. Ended is called afterwards on a goroutine of the hub's, one job at a time, in the order the jobs ended.
// An Ended that returns an error is called again with the same job until it succeeds or Close gives up, so writing a job
// twice must do no harm, and one that has nothing to write, as when the job's row has gone, returns nil.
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

// retryWaits are the waits between the tries to write one end, the last of them repeated for as long as it takes (D-08).
var retryWaits = [...]time.Duration{100 * time.Millisecond, 500 * time.Millisecond, 2 * time.Second, 10 * time.Second, 30 * time.Second}

// endWrite is the end of one job, waiting to be written.
type endWrite struct {
	e *entry
	// job is the copy taken as the job ended.
	job Job
}

// recordStart writes the start of a job. The write has the values of the start's context but does not end with it, so that
// a client that leaves cannot turn a recorded start into an unrecorded one, and it has startTimeout.
func (h *Hub) recordStart(ctx context.Context, job Job) error {
	if h.opt.Store == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), h.startTimeout)
	defer cancel()
	return h.opt.Store.Started(ctx, job)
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

// writeEnds writes the queued ends one after the other, and returns when the queue is empty. An end stays at the head of the
// queue, and its job in the hub, which goes on answering for it, until the write succeeds or drainEnds gives up.
func (h *Hub) writeEnds() {
	tries, hurry := 0, h.hurry
	for {
		h.mu.Lock()
		if len(h.ends) == 0 || h.quit.Err() != nil {
			close(h.written)
			h.written = nil
			h.mu.Unlock()
			return
		}
		// Only this goroutine takes from the queue, so the head stays the head while the lock is not held.
		next := h.ends[0]
		h.mu.Unlock()

		if h.writeEnd(next.job) {
			h.mu.Lock()
			next.e.unwritten = false
			h.ends[0] = endWrite{}
			h.ends = h.ends[1:]
			h.mu.Unlock()
			tries = 0
			continue
		}
		if h.quit.Err() != nil {
			continue
		}
		select {
		case <-h.after(retryWaits[min(tries, len(retryWaits)-1)]):
			tries++
		case <-hurry:
			// Close has begun and waits only so long: try at once, and wait briefly again after that. Once only, as the
			// channel stays closed.
			hurry, tries = nil, 0
		case <-h.quit.Done():
		}
	}
}

func (h *Hub) writeEnd(job Job) bool {
	ctx, cancel := context.WithTimeout(h.quit, persistTimeout)
	defer cancel()
	if err := h.opt.Store.Ended(ctx, job); err != nil {
		h.log().Warn("could not record the end of a job", "job", job.ID, "kind", job.Kind, "error", err)
		return false
	}
	return true
}

// drainEnds is the writer's part of Close. It cuts short the wait the writer may be in and gives the whole queue
// drainTimeout, then gives up: the rows of the jobs still queued read running, and the next start marks them interrupted,
// which is the honest answer for a state that was lost. Once it has given up, a later call returns at once.
func (h *Hub) drainEnds() {
	h.mu.Lock()
	written := h.written
	h.mu.Unlock()
	if written == nil || h.quit.Err() != nil {
		return
	}
	limit := h.after(drainTimeout)
	h.hurryOnce.Do(func() { close(h.hurry) })
	select {
	case <-written:
	case <-limit:
		h.giveUp()
		h.mu.Lock()
		lost := len(h.ends)
		h.mu.Unlock()
		if lost > 0 {
			h.log().Error("closing before the end of every job was recorded", "jobs", lost)
		}
	}
}

// log is where the hub reports what it could not write.
func (h *Hub) log() *slog.Logger {
	if h.logger != nil {
		return h.logger
	}
	return slog.Default()
}
