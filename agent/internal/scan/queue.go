// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"context"
	"fmt"

	"github.com/ianglennon/tierplan/proto/scanwire"
)

// listener is one scan stream waiting on an entry. Several streams listen to one
// entry when equal requests joined it.
type listener struct {
	jobID string
	// pending holds the progress frames not yet written, oldest first. A new frame
	// of the same state as the last one replaces it, so a slow stream sees every
	// state change but not every byte count. It is guarded by Service.mu.
	pending []scanwire.ScanProgress
	// wake tells the stream's writer that pending has something new.
	wake chan struct{}
}

func newListener(jobID string) *listener {
	return &listener{jobID: jobID, wake: make(chan struct{}, 1)}
}

// entry is one scan job: waiting in the queue, then running. Everything in it is
// guarded by Service.mu, except result, which is written once before done closes.
type entry struct {
	req       scanwire.ScanRequest
	key       string
	eff       Effective
	listeners []*listener
	started   bool
	state     string
	bytes     int64
	// ctx and cancel exist once the entry started. Cancelling stops the job when
	// its last listener went.
	ctx    context.Context
	cancel context.CancelFunc
	// stopDetail, when set, says why the job must end with code stopped: a result
	// that is not a report is replaced by it (finish).
	stopDetail string
	// stopped closes when stopDetail is set (stopLocked): a job that holds its slot
	// after a cancel stops holding it then, because the container is going anyway.
	stopped chan struct{}
	done    chan struct{}
	result  scanwire.ScanResult
	// invIn is a rematch's input: the gzip inventory the server sent. Nil for a scan.
	invIn []byte
	// inventory is the gzip inventory that goes to the server behind a report;
	// written once before done closes, like result. Nil when there is none.
	inventory []byte
}

// stopLocked ends a started job on purpose: its result becomes stopped with
// detail, and it is cancelled. The caller holds Service.mu.
func (e *entry) stopLocked(detail string) {
	if e.stopDetail == "" {
		close(e.stopped)
	}
	e.stopDetail = detail
	if e.cancel != nil {
		e.cancel()
	}
}

// queue holds the waiting jobs in arrival order and the running ones. It has no
// lock of its own; the Service's mutex guards it.
type queue struct {
	waiting []*entry
	running map[*entry]struct{}
}

func newQueue() queue {
	return queue{running: map[*entry]struct{}{}}
}

// joinKey is what makes two requests the same job: the same image in the engine,
// the same platform and the same effective limits (SCAN-01).
func joinKey(imageID, platform string, eff Effective) string {
	return fmt.Sprintf("%s\x00%s\x00%+v", imageID, platform, eff)
}

// enqueue adds a request. A request equal to a job that still waits joins it; a
// running job is never joined, because it has already started on its own copy of
// the image. A request that would make the waiting list longer than
// scanwire.MaxQueued gets code ErrBusy and nothing is queued.
func (q *queue) enqueue(req scanwire.ScanRequest, key string, eff Effective) (l *listener, e *entry, code string) {
	l = newListener(req.JobID)
	for _, w := range q.waiting {
		if w.key == key {
			w.listeners = append(w.listeners, l)
			return l, w, ""
		}
	}
	if len(q.waiting) >= scanwire.MaxQueued {
		return nil, nil, scanwire.ErrBusy
	}
	e = &entry{
		req:       req,
		key:       key,
		eff:       eff,
		listeners: []*listener{l},
		state:     scanwire.StateQueued,
		stopped:   make(chan struct{}),
		done:      make(chan struct{}),
	}
	q.waiting = append(q.waiting, e)
	return l, e, ""
}

// position is how many waiting jobs are ahead of e; zero for the next to start
// and for a job that already started.
func (q *queue) position(e *entry) int {
	for i, w := range q.waiting {
		if w == e {
			return i
		}
	}
	return 0
}

// pop takes the head of the waiting list and marks it started and running.
func (q *queue) pop() *entry {
	if len(q.waiting) == 0 {
		return nil
	}
	e := q.waiting[0]
	q.waiting = q.waiting[1:]
	e.started = true
	q.running[e] = struct{}{}
	return e
}

// removeWaiting takes e out of the waiting list.
func (q *queue) removeWaiting(e *entry) {
	for i, w := range q.waiting {
		if w == e {
			q.waiting = append(q.waiting[:i:i], q.waiting[i+1:]...)
			return
		}
	}
}
