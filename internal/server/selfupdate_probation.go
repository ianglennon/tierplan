// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/engine"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/selfupdate/launch"
	"github.com/ianglennon/tierplan/internal/selfupdate/outcome"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

const (
	// probationRetry is the pause after a report that did not work.
	probationRetry = time.Second
	// updatePass is how often a held server looks for the result of the update.
	updatePass = time.Second
	// lookTimeout bounds the question a held server asks its engine about its own container.
	lookTimeout = time.Minute
)

// probation is what a server does that starts in the middle of its own update: a helper has claimed the plan and there
// is no result yet. It asks its own /readyz and then writes ready.json, which is what the helper waits for (D-31). The
// helper may be of an older version, and reads only what is frozen.
type probation struct {
	dataDir     string
	folder      *exchange.Folder
	updateID    string
	version     string
	containerID string
	// after is how the pause between two tries is waited for.
	after func(time.Duration) <-chan time.Time
	// reported is closed once ready.json is written.
	reported chan struct{}
	log      *slog.Logger
}

// newProbation is the report of a server that the helper of st watches, nil for every other. A server of the old version
// is watched when it comes back (D-37).
func newProbation(dataDir string, st updateStart, version, containerID string, log *slog.Logger) *probation {
	if !st.reports {
		return nil
	}
	return &probation{
		dataDir: dataDir, folder: exchange.Open(dataDir), updateID: st.plan.UpdateID, version: version, containerID: containerID,
		after: time.After, reported: make(chan struct{}), log: log.With("update", st.plan.UpdateID),
	}
}

// run reports once: it asks with ask until the server answers and ready.json is written. A failure is logged and tried
// again every second while the update is unfinished.
func (p *probation) run(ctx context.Context, ask func(context.Context) error) {
	for {
		err := ask(ctx)
		if err == nil {
			err = p.folder.WriteReady(selfupdatewire.Ready{
				UpdateID: p.updateID, ContainerID: p.containerID, Version: p.version, At: time.Now().UTC(),
			})
		}
		if err == nil {
			p.log.Info("told the update helper that this server is ready", "version", p.version)
			close(p.reported)
			return
		}
		if ctx.Err() != nil {
			return
		}
		p.log.Warn("could not tell the update helper that this server is ready; trying again", "error", err)
		select {
		case <-ctx.Done():
			return
		case <-p.after(probationRetry):
		}
		// What cannot be read counts as unfinished, so the next try is made.
		if unfinished, _ := exchange.Unfinished(p.dataDir); !unfinished {
			return
		}
	}
}

// reportReady runs the probation's report beside the listener on addr. The returned function ends it and waits for it.
func (s *Server) reportReady(ctx context.Context, addr string) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	certFile := HealthcheckCertFile(s.cfg)
	var wg sync.WaitGroup
	wg.Go(func() {
		s.probation.run(ctx, func(ctx context.Context) error { return askReady(ctx, addr, certFile) })
	})
	return func() {
		cancel()
		wg.Wait()
	}
}

// updateWatch ends what a start found in the update folder: it tells an outcome, and on a held server waits for one
// first.
type updateWatch struct {
	starter     starter
	start       updateStart
	socketPath  string
	containerID string
	deps        outcome.Deps
	// clock is what a held server waits and counts by.
	clock stackops.Clock
	log   *slog.Logger
	// settled is closed once Build has settled what comes before the update: a restore that waits for its end (D-25).
	settled chan struct{}
	// lifted is closed once a held server has started its workers and lifted the hold.
	lifted chan struct{}
	// followed is closed once the result of a rolled back update is not followed any more.
	followed chan struct{}

	// mu guards closed and engine.
	mu     sync.Mutex
	closed bool
	engine *dockerx.Client
	// sup looks after the helper. Only await uses it.
	sup *launch.Supervisor
}

// docker is the client of the server's own engine, which is made when first needed.
func (w *updateWatch) docker() (*dockerx.Client, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.engine == nil {
		c, err := dockerx.New(engine.LocalSocketTransport{Path: w.socketPath})
		if err != nil {
			return nil, err
		}
		w.engine = c
	}
	return w.engine, nil
}

// await is the loop of a held server: until there is a result it reads the folder every updatePass and looks after the
// helper every launch.SuperviseEvery. It then tells the result, and is false when the server stops first. It writes
// nothing to the engine but what brings the helper back and the restart policy of the server's own container.
func (w *updateWatch) await(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case <-w.settled:
	}
	st := w.start
	said := reason(st.why)
	var looked time.Time
	for st.part == partHeld {
		if now := w.clock.Now(); looked.IsZero() || now.Sub(looked) >= launch.SuperviseEvery {
			looked = now
			w.look(ctx, st)
		}
		select {
		case <-ctx.Done():
			return false
		case <-w.clock.After(updatePass):
		}
		st = w.starter.role()
		if why := reason(st.why); why != said {
			if said = why; why != "" {
				w.log.Warn("cannot read where the update stands", "error", st.why)
			}
		}
	}
	w.log.Info("the update has ended; TierPlan accepts changes again")
	w.tell(ctx, st)
	return ctx.Err() == nil
}

func reason(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// look brings the helper back when it needs it, and ends the update without it when it is lost (D-22, D-74).
func (w *updateWatch) look(ctx context.Context, st updateStart) {
	if !st.planRead {
		return
	}
	engine, err := w.docker()
	if err != nil {
		w.log.Warn("could not look after the update helper", "error", err)
		return
	}
	if w.sup == nil || w.sup.Plan.UpdateID != st.plan.UpdateID {
		w.sup = &launch.Supervisor{Engine: engine, Folder: w.starter.folder, Plan: st.plan, Clock: w.clock, Log: w.log}
	}
	// A missing helper is made from the inspect of this server.
	if w.sup.Self.ID == "" && w.containerID != "" {
		cctx, cancel := context.WithTimeout(ctx, lookTimeout)
		self, err := engine.ContainerInspectFull(cctx, w.containerID)
		cancel()
		if err == nil {
			w.sup.Self = self
		} else if ctx.Err() == nil {
			w.log.Warn("could not inspect the server's own container", "error", err)
		}
	}
	if err := w.sup.Check(ctx); err != nil && ctx.Err() == nil {
		w.log.Warn("could not look after the update helper", "update", st.plan.UpdateID, "error", err)
	}
	if w.sup.Lost() {
		if _, err := w.sup.EndLost(ctx); err != nil && ctx.Err() == nil {
			w.log.Error("could not end the update without its helper", "update", st.plan.UpdateID, "error", err)
		}
	}
}

// goOn runs start, unless the server has begun to close.
func (w *updateWatch) goOn(start func()) {
	w.mu.Lock()
	closed := w.closed
	w.mu.Unlock()
	if closed {
		return
	}
	start()
	close(w.lifted)
}

// stop keeps a held server from starting its workers from now on. It comes before the background work is ended.
func (w *updateWatch) stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
}

// release closes the engine client, once the background work has ended.
func (w *updateWatch) release() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.engine != nil {
		_ = w.engine.Close()
	}
}
