// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/wire"
)

const (
	// ProgressEvery is the longest a queued or running job's stream goes without a
	// progress frame, so the server's 60 s idle gap never fires on a healthy agent.
	ProgressEvery = 15 * time.Second
	// MaxConcurrency is the most scans the agent runs at once, whatever the host
	// owner asked for (D-06).
	MaxConcurrency = 4
	// ensureTimeout bounds one ensureContainer, which may pull the scanner image.
	ensureTimeout = 10 * time.Minute
)

// limits returns the host's effective limits and fixes the engine's API version,
// both read from the engine once. A host below 1 GiB answers host_too_small.
func (s *Service) limits(ctx context.Context) (Effective, error) {
	s.mu.Lock()
	if s.hostSet {
		h := s.host
		s.mu.Unlock()
		return h, nil
	}
	s.mu.Unlock()

	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	s.mu.Lock()
	if s.hostSet {
		h := s.host
		s.mu.Unlock()
		return h, nil
	}
	s.mu.Unlock()

	api, err := s.eng.Ping(ctx)
	if err != nil {
		return Effective{}, &scanError{Code: scanwire.ErrScannerError, Reason: wire.ScanReasonEngineUnreachable, Detail: "ask the engine for its API version: " + err.Error()}
	}
	mem, ncpu, err := s.eng.Info(ctx)
	if err != nil {
		return Effective{}, &scanError{Code: scanwire.ErrScannerError, Reason: wire.ScanReasonEngineUnreachable, Detail: "ask the engine about the host: " + err.Error()}
	}
	def, err := Defaults(mem, ncpu)
	if errors.Is(err, ErrHostTooSmall) {
		return Effective{}, &scanError{Code: scanwire.ErrHostTooSmall, Reason: wire.ScanReasonHostTooSmall, Detail: err.Error()}
	}
	if err != nil {
		return Effective{}, &scanError{Code: scanwire.ErrScannerError, Detail: err.Error()}
	}
	eff := Apply(def, s.cfg.Ceilings)
	if eff.Concurrency > MaxConcurrency {
		eff.Concurrency = MaxConcurrency
		eff = eff.finish()
	}
	// The host owner's settings are ceilings: a value the host cannot give is cut
	// to what it can, once, and said in the log (AG-06, IN-02).
	eff, notes := ClampToHost(eff, mem, ncpu)
	for _, n := range notes {
		s.log.Warn("scan limits cut to fit the host", "detail", n)
	}
	s.mu.Lock()
	s.host, s.apiVersion, s.hostSet = eff, api, true
	s.mu.Unlock()
	return eff, nil
}

// resultOf turns an error into the result that carries its code.
func resultOf(err error) scanwire.ScanResult {
	var se *scanError
	if errors.As(err, &se) {
		return failure(se.Code, se.Detail)
	}
	return failure(scanwire.ErrScannerError, err.Error())
}

// admit validates nothing: it takes a request that passed validateRequest, finds
// the image in the engine, derives the job's limits and queues it. It returns the
// stream's listener, the entry and its queue position, or the result that ends
// the request at once (image_gone, host_too_small, busy, stopped).
func (s *Service) admit(ctx context.Context, req scanwire.ScanRequest) (*listener, *entry, int, *scanwire.ScanResult) {
	cctx, cancel := context.WithTimeout(ctx, engineCallTimeout)
	defer cancel()
	img, err := s.eng.ImageInspect(cctx, req.Image)
	if err != nil {
		res := resultOf(err)
		if errors.Is(err, ErrNotFound) {
			res = failure(scanwire.ErrImageGone, "the image is no longer on this host")
		}
		return nil, nil, 0, &res
	}
	return s.enqueue(cctx, req, nil, func(eff Effective) string { return joinKey(img.ID, req.Platform, eff) })
}

// enqueue derives a request's limits and queues it, for admit and admitRematch. It
// returns what they do. inventory is a rematch's input, kept on its entry.
func (s *Service) enqueue(ctx context.Context, req scanwire.ScanRequest, inventory []byte, keyOf func(Effective) string) (*listener, *entry, int, *scanwire.ScanResult) {
	host, err := s.limits(ctx)
	s.noteHost(err)
	if err != nil {
		res := resultOf(err)
		return nil, nil, 0, &res
	}
	eff := ForRequest(host, req.Limits, req.BudgetSeconds)
	key := keyOf(eff)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.stopping {
		res := failure(scanwire.ErrStopped, "the agent is stopping")
		return nil, nil, 0, &res
	}
	// A request after scanning was turned off makes the container and the volume
	// again, lazily, in the scheduler.
	s.off = false
	l, e, code := s.q.enqueue(req, key, eff)
	if code != "" {
		res := failure(code, "the agent already holds as many waiting scans as it takes")
		return nil, nil, 0, &res
	}
	if e.invIn == nil {
		e.invIn = inventory
	}
	pos := s.q.position(e)
	s.pushLocked(l, scanwire.ScanProgress{T: scanwire.TypeScanProgress, JobID: l.jobID, State: scanwire.StateQueued, QueuePosition: pos})
	s.signalLocked()
	return l, e, pos, nil
}

// signalLocked wakes the scheduler.
func (s *Service) signalLocked() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// pushLocked queues a progress frame for a listener. A frame of the state the last
// pending one has replaces it.
func (s *Service) pushLocked(l *listener, p scanwire.ScanProgress) {
	if n := len(l.pending); n > 0 && l.pending[n-1].State == p.State {
		l.pending[n-1] = p
	} else {
		l.pending = append(l.pending, p)
	}
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

// nextPending takes the oldest pending frame of a listener.
func (s *Service) nextPending(l *listener) (scanwire.ScanProgress, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(l.pending) == 0 {
		return scanwire.ScanProgress{}, false
	}
	p := l.pending[0]
	l.pending = l.pending[1:]
	return p, true
}

// snapshot is the entry's state right now, for a listener's periodic frame.
func (s *Service) snapshot(e *entry, l *listener) scanwire.ScanProgress {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := scanwire.ScanProgress{T: scanwire.TypeScanProgress, JobID: l.jobID, State: e.state, Bytes: e.bytes}
	if !e.started {
		p.State = scanwire.StateQueued
		p.QueuePosition = s.q.position(e)
	}
	return p
}

// report records what a running job says about itself and tells its listeners.
func (s *Service) report(e *entry, p scanwire.ScanProgress) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e.state, e.bytes = p.State, p.Bytes
	for _, l := range e.listeners {
		s.pushLocked(l, scanwire.ScanProgress{T: scanwire.TypeScanProgress, JobID: l.jobID, State: p.State, Bytes: p.Bytes})
	}
}

// renumberLocked tells the waiting jobs their new positions after the head left.
func (s *Service) renumberLocked() {
	for i, e := range s.q.waiting {
		for _, l := range e.listeners {
			s.pushLocked(l, scanwire.ScanProgress{T: scanwire.TypeScanProgress, JobID: l.jobID, State: scanwire.StateQueued, QueuePosition: i})
		}
	}
}

// detach removes a listener whose stream ended. A waiting job nobody listens to is
// dropped; a running one is cancelled, so its export stops and nothing is sent or
// kept for it.
func (s *Service) detach(e *entry, l *listener) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, x := range e.listeners {
		if x == l {
			e.listeners = append(e.listeners[:i:i], e.listeners[i+1:]...)
			break
		}
	}
	if len(e.listeners) > 0 {
		return
	}
	if !e.started {
		s.q.removeWaiting(e)
		s.renumberLocked()
		return
	}
	if e.cancel != nil {
		e.cancel()
	}
}

// finish ends an entry: it frees its slot, keeps its result for the listeners and
// wakes the scheduler. A result that is not a report becomes stopped when the job
// was ended on purpose (scanning off, a stop, another job's deadline) or the agent
// is closing.
func (s *Service) finish(e *entry, res scanwire.ScanResult) {
	s.finishWith(e, res, nil)
}

// finishWith is finish for a job that also has an inventory to send behind its
// report. The inventory goes only with a report: a result replaced by stopped, or
// that is an error, sends none.
func (s *Service) finishWith(e *entry, res scanwire.ScanResult, inventory []byte) {
	res.T = scanwire.TypeScanResult
	s.mu.Lock()
	defer s.mu.Unlock()
	if res.Report == nil {
		switch {
		case e.stopDetail != "":
			res = failure(scanwire.ErrStopped, e.stopDetail)
			res.T = scanwire.TypeScanResult
		case s.ctx.Err() != nil:
			res = failure(scanwire.ErrStopped, "the agent is stopping")
			res.T = scanwire.TypeScanResult
		}
	}
	delete(s.q.running, e)
	e.result = res
	if res.Report != nil {
		e.inventory = inventory
	}
	// A finished entry stays reachable through its listeners until the last stream
	// detaches; it does not keep a rematch's input of up to 8 MiB meanwhile (IN-03).
	e.invIn = nil
	if e.cancel != nil {
		e.cancel()
	}
	close(e.done)
	s.signalLocked()
}

// schedule is the scheduler: it starts the head of the queue whenever fewer than
// Concurrency jobs run, and only after ensureContainer says the one scanner
// container is there (SC2). It also stops the container once it has been idle for
// IdleTimeout (D-02).
func (s *Service) schedule() {
	defer s.wg.Done()
	var idle <-chan time.Time
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.wake:
		case <-idle:
			idle = nil
			s.idleStop()
		}
		// A DB sync waiting for the container is served first: it needs the same
		// container a job does, and only this goroutine makes it.
		s.serveDBWant()
		// A received DB is installed between jobs: the install is granted once none
		// runs, and no job starts until it is over.
		s.grantInstall()
		dispatched := false
		for s.dispatchOne() {
			dispatched = true
		}
		// The timer runs while the container sits unused and is dropped as soon as
		// there is work or no container; a new request cancels it by being work. A
		// job started here cancels it even when it has already ended by the time
		// idleNow looks, or the old timer would stop the container early.
		if dispatched {
			idle = nil
		}
		if s.idleNow() {
			if idle == nil {
				idle = s.clk.After(IdleTimeout)
			}
		} else {
			idle = nil
		}
	}
}

// dispatchOne starts one job if there is room and one waits.
func (s *Service) dispatchOne() bool {
	s.mu.Lock()
	if s.closed || s.stopping || len(s.q.waiting) == 0 {
		s.mu.Unlock()
		return false
	}
	if s.installWant != nil || s.installing {
		// A DB install is pending or running (D-10): the swap goes first. The sync
		// signals the scheduler when it clears installing.
		hook := s.onInstallHold
		s.mu.Unlock()
		if hook != nil {
			hook()
		}
		return false
	}
	if len(s.q.running) >= max(s.host.Concurrency, 1) {
		s.mu.Unlock()
		return false
	}
	if s.killing > 0 {
		// Another job's deadline is killing and removing the container: a job started
		// now would reuse or race the dying container (AG-08). killDone wakes the
		// scheduler again.
		hook := s.onKillWait
		s.mu.Unlock()
		if hook != nil {
			hook()
		}
		return false
	}
	head := s.q.waiting[0]
	// A job whose limits differ from the container's waits until the container is
	// empty, then the container is made again with the job's limits.
	recreate := s.haveContainer && !sameContainerLimits(s.contEff, head.eff)
	if recreate && len(s.q.running) > 0 {
		s.mu.Unlock()
		return false
	}
	e := s.q.pop()
	e.ctx, e.cancel = context.WithCancel(s.ctx)
	api := s.apiVersion
	s.renumberLocked()
	s.mu.Unlock()

	if !s.acquireLife(e.ctx) {
		// Scanning was turned off, the agent is stopping, or every listener went.
		s.finish(e, failure(scanwire.ErrScannerError, "the job was cancelled"))
		return true
	}
	// The ensure runs under the job's context, so scan_off, Stop and the last
	// listener leaving abort a slow pull instead of waiting for it (AG-02).
	id, err := s.prepareContainer(e.ctx, e.eff, recreate)
	s.releaseLife()
	if e.ctx.Err() != nil {
		// Scanning was turned off, the agent is stopping, or every listener went
		// while the container was being made ready.
		s.finish(e, failure(scanwire.ErrScannerError, "the job was cancelled"))
		return true
	}
	if err != nil {
		s.log.Warn("could not get the scanner container ready", "error", err)
		s.finish(e, resultOf(err))
		return true
	}

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		j := job{
			req:        e.req,
			eff:        e.eff,
			progress:   func(p scanwire.ScanProgress) { s.report(e, p) },
			beforeKill: func() { s.containerKilled(e) },
			afterKill:  s.killDone,
			stopped:    e.stopped,
		}
		var res jobResult
		if e.req.Mode == scanwire.ModeRematch {
			res = s.runRematch(e.ctx, id, j, e.invIn)
		} else {
			res = s.runJob(e.ctx, id, api, j)
		}
		s.noteTrailer(res.Trailer)
		if res.ContainerKilled {
			s.log.Warn("the scanner container was killed at a job's deadline; the other jobs in it ended as stopped")
		}
		s.finishWith(e, res.Result, res.Inventory)
	}()
	return true
}

// prepareContainer makes the container ready for a job under eff and records
// what it was made with. With recreate it first removes the container, which has
// no running job. jobCtx is the job's context: ending it aborts the ensure, a pull
// included. The caller holds the life slot.
func (s *Service) prepareContainer(jobCtx context.Context, eff Effective, recreate bool) (string, error) {
	ctx, cancel := context.WithTimeout(jobCtx, ensureTimeout)
	defer cancel()
	s.mu.Lock()
	had := s.haveContainer
	s.mu.Unlock()
	if recreate {
		if err := s.removeContainer(ctx); err != nil {
			return "", fmt.Errorf("scan: remove the scanner container before it is made again with other limits: %w", err)
		}
	}
	id, err := s.ensureContainer(ctx, eff)
	s.noteEnsure(err)
	s.mu.Lock()
	s.haveContainer = err == nil
	if err == nil {
		s.contEff, s.containerID = eff, id
	}
	s.mu.Unlock()
	if err == nil && (!had || recreate) {
		// A container was made: the hello's container and volume flags change.
		s.refreshAsync()
	}
	return id, err
}

// sameContainerLimits says whether two jobs can share one container: it is made
// with a memory and a CPU limit, and a job with other ones needs another.
func sameContainerLimits(a, b Effective) bool {
	return a.ContainerMemory == b.ContainerMemory && a.NanoCPUs == b.NanoCPUs
}

// containerKilled is called when a job's hard deadline passed, before the
// container is killed. Every other job in the container ends as stopped, not as
// the scanner error the kill would make of it (D-09a); the job that overran keeps
// its timeout. The next job gets a fresh container.
func (s *Service) containerKilled(killer *entry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for e := range s.q.running {
		if e == killer {
			continue
		}
		e.stopLocked("the scanner container was restarted after another job overran its budget")
	}
	s.haveContainer = false
	// No job starts until the kill and the removal are done (killDone).
	s.killing++
}

// killDone is called when a kill that containerKilled announced is over: the
// scheduler may start jobs again, in a fresh container.
func (s *Service) killDone() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.killing--
	s.signalLocked()
}

// Close stops the scheduler and every running job, ends the waiting ones with
// code stopped and releases the engine client. It is safe to call twice.
func (s *Service) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		s.cancel()
		s.wg.Wait()

		s.mu.Lock()
		for _, e := range s.q.waiting {
			e.result = failure(scanwire.ErrStopped, "the agent is stopping")
			e.result.T = scanwire.TypeScanResult
			close(e.done)
		}
		s.q.waiting = nil
		s.mu.Unlock()

		if c, ok := s.eng.(io.Closer); ok {
			s.closeErr = c.Close()
		}
	})
	return s.closeErr
}
