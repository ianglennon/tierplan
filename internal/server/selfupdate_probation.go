// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// probationRetry is the pause after a report that did not work.
const probationRetry = time.Second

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

// newProbation reads the exchange folder of dataDir. It is nil unless this server is watched: a plan whose new or old
// version is version, a claim by the helper and no result of that update. A server of the old version is watched when
// it comes back (D-37). A folder that cannot be read is logged, and the server reports nothing.
func newProbation(dataDir, version, containerID string, log *slog.Logger) *probation {
	f := exchange.Open(dataDir)
	plan, there, err := f.ReadPlan()
	if err != nil {
		log.Error("the plan of an update cannot be read", "error", err)
		return nil
	}
	if !there || (version != plan.To.Version && version != plan.From.Version) {
		return nil
	}
	claim, there, err := f.ReadClaim()
	if err != nil {
		log.Error("the claim of an update cannot be read", "error", err)
		return nil
	}
	if !there || claim.By != selfupdatewire.PartyHelper || claim.UpdateID != plan.UpdateID {
		return nil
	}
	res, there, err := f.ReadResult()
	if err != nil {
		log.Error("the result of an update cannot be read", "error", err)
		return nil
	}
	if there && res.UpdateID == plan.UpdateID {
		return nil
	}
	return &probation{
		dataDir: dataDir, folder: f, updateID: plan.UpdateID, version: version, containerID: containerID,
		after: time.After, reported: make(chan struct{}), log: log.With("update", plan.UpdateID),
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
