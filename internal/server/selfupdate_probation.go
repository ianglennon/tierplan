// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/engine"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/selfupdate/faults"
	"github.com/ianglennon/tierplan/internal/selfupdate/launch"
	"github.com/ianglennon/tierplan/internal/selfupdate/outcome"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/updatehelper"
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
	if faults.NeverReady {
		p.log.Warn("test fault: this server never says that it is ready")
		return
	}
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
			faults.DieLater() // nothing, but in a test build that is to die now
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
		if !p.waitedFor() {
			return
		}
	}
}

// waitedFor is whether the helper may still be waiting for this server: the update is unfinished, or was rolled back and
// the old server is watched (D-37). What cannot be read counts as waited for, so the next try is made.
func (p *probation) waitedFor() bool {
	if unfinished, _ := exchange.Unfinished(p.dataDir); unfinished {
		return true
	}
	res, there, err := p.folder.ReadResult()
	return err != nil || (there && res.UpdateID == p.updateID && res.Outcome == selfupdatewire.OutcomeRolledBack)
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

// sickAfterReady is h, except in a test build whose server is to be sick: there /healthz fails once the server has said
// that it is ready, and so does the health command.
func (s *Server) sickAfterReady(h http.Handler) http.Handler {
	if !faults.Sick || s.probation == nil {
		return h
	}
	reported := s.probation.reported
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			select {
			case <-reported:
				http.Error(w, "test fault: this server is sick", http.StatusInternalServerError)
				return
			default:
			}
		}
		h.ServeHTTP(w, r)
	})
}

// updateWatch ends what a start found in the update folder: it tells an outcome and settles the rollout, and on a held
// server waits for an outcome first.
type updateWatch struct {
	starter     starter
	start       updateStart
	dataDir     string
	socketPath  string
	containerID string
	deps        outcome.Deps
	// rollout is judged once the outcome is told, and settleStep, when a test set it, is called before and after.
	rollout    *rollout.Store
	settleStep func(string)
	// clock is what a held server waits and counts by.
	clock stackops.Clock
	log   *slog.Logger
	// settled is closed once Build has settled what comes before the update: a restore that waits for its end (D-25).
	settled chan struct{}
	// lifted is closed once a held server has started its workers and lifted the hold.
	lifted chan struct{}
	// followed is closed once the result of a rolled back update is not followed any more.
	followed chan struct{}
	// step is called at each step of the end of a hold, when a test set it.
	step func(string)

	// mu guards closed and engine.
	mu     sync.Mutex
	closed bool
	engine *dockerx.Client
	// sup looks after the helper, and unreadPlan is the wait beside a plan that cannot be read. Only await uses them.
	sup        *launch.Supervisor
	unreadPlan struct {
		lastLook, beat time.Time
		silent         time.Duration
		unreadable     launch.Unreadable
	}
}

func (w *updateWatch) reached(step string) {
	if w.step != nil {
		w.step(step)
	}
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

// conclude is what comes between an update and the first worker, at a normal start and at the end of a held one alike:
// the outcome is told, then the open rollout is settled by the version that runs (D-06, D-17). Nothing of it stops the
// server. An outcome that was not told leaves a rollout at the server stage as it is, and what could not be settled stays
// held by the gate, which reads the database, until the next start.
func (w *updateWatch) conclude(ctx context.Context, st updateStart) {
	told := w.tell(ctx, st)
	w.settleStage("before")
	if err := w.rollout.Settle(context.WithoutCancel(ctx), w.starter.version, !told); err != nil {
		w.log.Error("could not settle the update of the proxies and agents; the next start tries again", "error", err)
	}
	w.settleStage("after")
}

func (w *updateWatch) settleStage(step string) {
	if w.settleStep != nil {
		w.settleStep(step)
	}
}

// await is the loop of a held server: until there is a result it reads the folder every updatePass and looks after the
// helper every launch.SuperviseEvery. It then tells the result, settles the rollout and returns what it found, and is
// false when the server stops first. It writes nothing to the engine but what brings the helper back and the restart
// policy of the server's own container.
func (w *updateWatch) await(ctx context.Context) (updateStart, bool) {
	select {
	case <-ctx.Done():
		return updateStart{}, false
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
			return updateStart{}, false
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
	w.conclude(ctx, st)
	w.reached("told")
	return st, ctx.Err() == nil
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
		w.lookWithoutPlan(ctx)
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
		err := w.clearTheWay(ctx, st.plan.UpdateID)
		if err == nil {
			_, err = w.sup.EndLost(ctx)
		}
		if err != nil && ctx.Err() == nil {
			w.log.Error("could not end the update without its helper", "update", st.plan.UpdateID, "error", err)
		}
	}
}

// goOn runs start, unless the server has begun to close. Close waits in stop while start runs, so that no worker is
// started after it began. start therefore asks nothing of w that takes mu.
func (w *updateWatch) goOn(start func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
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

// clearTheWay puts aside a result.json that is in the way of the one that ends the update updateID: one that cannot be
// read, or one of another update, which is told first.
func (w *updateWatch) clearTheWay(ctx context.Context, updateID string) error {
	res, there, err := w.starter.folder.ReadResult()
	switch {
	case err != nil:
		w.log.Warn("the result of an update cannot be read, so it is put aside", "error", err)
	case !there || res.UpdateID == updateID:
		return nil
	default:
		if err := outcome.Deliver(ctx, w.deps, res); err != nil {
			return err
		}
	}
	return w.starter.folder.SetAside(selfupdatewire.ResultFile)
}

// lookWithoutPlan waits beside a plan that cannot be read. There is no helper to bring back, so the server waits for the
// helper's result and its signs alone, and ends the update when none has come for launch.LostAfter. A sign is counted as
// launch.Supervisor counts it: by what the server has seen itself.
func (w *updateWatch) lookWithoutPlan(ctx context.Context) {
	f := w.starter.folder
	claim, claimed, claimErr := f.ReadClaim()
	journal, journaled, journalErr := f.ReadJournal()
	claimed, journaled = claimed && claimErr == nil, journaled && journalErr == nil
	id := claim.UpdateID
	if !claimed {
		id = journal.UpdateID
	}
	// The helper read the plan and has ended the update.
	if res, there, err := f.ReadResult(); id != "" && there && err == nil && res.UpdateID == id {
		if err := f.SetAside(selfupdatewire.PlanFile); err != nil {
			w.log.Error("could not put the plan aside", "update", id, "error", err)
		}
		return
	}

	wait := &w.unreadPlan
	now := w.clock.Now()
	var gap time.Duration
	if !wait.lastLook.IsZero() {
		gap = min(max(0, now.Sub(wait.lastLook)), launch.SuperviseEvery+lookTimeout)
	}
	wait.lastLook = now
	wait.silent += gap
	// A helper that lives cannot read the plan either, and waits.
	wait.unreadable.Look(gap, f, w.log)
	if journaled && !journal.BeatAt.Equal(wait.beat) {
		wait.beat, wait.silent = journal.BeatAt, 0
	}
	if wait.silent < launch.LostAfter {
		return
	}
	if err := w.endWithoutPlan(ctx, id, journal); err != nil {
		w.log.Error("could not end the update whose plan cannot be read", "update", id, "error", err)
		return
	}
	w.log.Error("the plan of an update cannot be read and the helper gave no sign: the update ended and nothing was put back",
		"update", id, "claimed_by", string(claim.By), "step", string(journal.Step), "new_container", journal.NewContainerID,
		"snapshots", w.snapshots())
}

// endWithoutPlan writes the result of the update id, if anything names it, and puts the plan aside. id comes from the
// claim or the journal, and else from the database's note of the unfinished update.
func (w *updateWatch) endWithoutPlan(ctx context.Context, id string, journal selfupdatewire.Journal) error {
	note, noted, err := outcome.Pending(ctx, w.deps)
	if err != nil {
		return err
	}
	if id == "" && noted {
		id = note.UpdateID
	}
	if id != "" {
		// Without the plan, the note alone says whether the update was of a service.
		ours := noted && note.UpdateID == id
		res := selfupdatewire.Result{
			UpdateID: id, Outcome: selfupdatewire.OutcomeFailed, By: selfupdatewire.PartyServer, Step: journal.Step,
			Reason: selfupdatewire.ReasonStateChanged, FinishedAt: w.clock.Now().UTC(), Service: ours && note.Service,
		}
		if res.Step == "" {
			res.Step = selfupdatewire.StepClaim
		}
		if ours {
			res.From, res.To, res.JobID, res.Actor, res.StartedAt = note.From, note.To, note.JobID, note.Actor, note.StartedAt
		}
		if err := w.clearTheWay(ctx, id); err != nil {
			return err
		}
		if _, err := w.starter.folder.WriteFirstResult(res); err != nil {
			return err
		}
	}
	return w.starter.folder.SetAside(selfupdatewire.PlanFile)
}

// snapshots are the names of the files in backups/, where the snapshot of an update is.
func (w *updateWatch) snapshots() []string {
	entries, err := os.ReadDir(filepath.Join(w.dataDir, selfupdatewire.BackupsDir))
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// follow reads the result of a rolled back update for as long as its helper is there, which can still turn it into
// failed, and tells that too (D-36). st is what the server started with or ended its hold on.
func (w *updateWatch) follow(ctx context.Context, st updateStart) {
	if !st.planRead || st.result == nil || st.result.UpdateID != st.plan.UpdateID ||
		st.result.Outcome != selfupdatewire.OutcomeRolledBack {
		return
	}
	defer close(w.followed)
	select {
	case <-ctx.Done():
		return
	case <-w.settled:
	}
	var looked time.Time
	for {
		gone := false
		if now := w.clock.Now(); looked.IsZero() || now.Sub(looked) >= launch.SuperviseEvery {
			looked = now
			gone = w.helperGone(ctx, st.plan.UpdateID)
		}
		// Read after the look, so that what a helper wrote before it removed itself is not missed.
		res, there, err := w.starter.folder.ReadResult()
		switch {
		case err != nil:
			w.log.Debug("cannot read the result of the update", "update", st.plan.UpdateID, "error", err)
		case !there || res.UpdateID != st.plan.UpdateID:
			return
		case res.Outcome != selfupdatewire.OutcomeRolledBack:
			if err = outcome.Deliver(ctx, w.deps, res); err == nil {
				return
			}
			w.log.Error("could not record how the update ended; trying again", "update", res.UpdateID, "error", err)
		}
		if gone && err == nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-w.clock.After(updatePass):
		}
	}
}

// helperGone is whether the engine says that the helper of the update is not there.
func (w *updateWatch) helperGone(ctx context.Context, updateID string) bool {
	engine, err := w.docker()
	if err != nil {
		return false
	}
	cctx, cancel := context.WithTimeout(ctx, lookTimeout)
	defer cancel()
	_, err = engine.ContainerInspectFull(cctx, updatehelper.NamePrefix+updateID)
	return dockerx.IsNotFound(err)
}
