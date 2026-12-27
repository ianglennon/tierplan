// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"log/slog"
	"sync/atomic"

	"github.com/ianglennon/tierplan/internal/acme"
	"github.com/ianglennon/tierplan/internal/agents"
	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/backup"
	"github.com/ianglennon/tierplan/internal/buildinfo"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/ingresscert"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/release"
	"github.com/ianglennon/tierplan/internal/selfupdate"
	"github.com/ianglennon/tierplan/internal/selfupdate/driver"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/store"
)

// WithSelfProcess supplies what the process knows of itself: the container ID that WithSelfContainerID sets alone, and
// the mounts and the sign of a container that the reader of the install shape needs (D-40, D-46). The command line
// reads it before the privilege drop (RESEARCH A9) and passes it in, so Build never probes /proc itself.
func WithSelfProcess(p envs.SelfProcess) Option {
	return func(o *buildOptions) { o.self = p }
}

// WithFreeBytes replaces what asks how much is free on the volume of a folder when the readiness of an update is asked
// (servertest.Options.FreeBytes). It exists for tests that need a full volume: it is a Go option only, so a production
// build always asks the volume. The check before a migration does not use it.
func WithFreeBytes(f func(string) (uint64, error)) Option {
	return func(o *buildOptions) { o.freeBytes = f }
}

// busyNow is the work in progress that an update of this server would interrupt, asked of where it is (D-19). It is
// kinds and counts only and tells of no environment, stack or person (D-20). A kind with nothing in progress is left out.
//
//   - A running job of the hub is restore, acme_order or job by its kind, so that an order or a restore is not counted
//     twice. A deploy is a job and holds its environment's lock, so it shows as both.
//   - A held operation lock is operation_lock, and an agent update or removal that is not answered is agent_update.
//   - A change of several steps that takes no lock and is no job counts as operation_lock too: a rotation, a service
//     created or changed with its objects, and a drain that moves the virtual IP first (inflight).
//   - A scheduled backup that is being made is backup: it is neither a job nor under a lock, and is not made up for.
//   - A restore being applied, a running restore job, a requested restart and a restore marker are one restore, not
//     four. A marker that cannot be read is still a pending restore.
//
// Not counted, because they only read or are not work of their own: update checks, the release check, statistics, drift
// checks, open shells and logs, and the periodic vulnerability scans (D-47; a scan that a person started is a job). A
// run across environments is counted by the jobs it starts. A change that is one request to an engine, such as a scale,
// a restart of a container or the removal of a secret, is not counted either: the engine sees it through.
func busyNow(jobHub *jobs.Hub, locks *stackops.Locks, inflight *stackops.Inflight, updater *agents.Updater, backups *backup.Scheduler, restart *restarter, applying *atomic.Bool, dataDir string, log *slog.Logger) []selfupdate.Busy {
	running, orders, restoring := 0, 0, applying.Load() || restart.pending()
	for _, j := range jobHub.List(func(j jobs.Job) bool { return !j.Finished() }) {
		switch j.Kind {
		case api.RestoreJobKind:
			restoring = true
		case acme.JobKind, ingresscert.JobKind:
			orders++
		default:
			running++
		}
	}
	_, marked, err := backup.ReadMarker(dataDir)
	if err != nil {
		log.Warn("the restore marker cannot be read, so a restore counts as pending", "step", "work in progress: read the restore marker", "error", err)
	}
	restores := 0
	if restoring || marked {
		restores = 1
	}

	scheduled := 0
	if backups.Running() {
		scheduled = 1
	}

	var busy []selfupdate.Busy
	for _, b := range []selfupdate.Busy{
		{Kind: selfupdate.BusyJob, Count: running},
		{Kind: selfupdate.BusyOperationLock, Count: locks.Count() + inflight.Count()},
		{Kind: selfupdate.BusyRestore, Count: restores},
		{Kind: selfupdate.BusyBackup, Count: scheduled},
		{Kind: selfupdate.BusyACMEOrder, Count: orders},
		{Kind: selfupdate.BusyAgentUpdate, Count: updater.Pending()},
	} {
		if b.Count > 0 {
			busy = append(busy, b)
		}
	}
	return busy
}

// buildSelfUpdate makes the reader of TierPlan's own install, on the server's socket and on what WithSelfProcess or
// WithSelfContainerID gave, and on releases, which says what there is to move to. The readiness of an update is measured
// with databaseSize and freeBytes (nil asks the volume) and asks busy for the work in progress. It makes no request:
// each read is made when it is asked for. It is built for every server, a development build and one with the release
// check off included (D-26).
func buildSelfUpdate(socketPath string, self envs.SelfProcess, dataDir string, releases *release.Service,
	databaseSize func() (int64, error), freeBytes func(string) (uint64, error), busy func() []selfupdate.Busy, log *slog.Logger,
) *selfupdate.Service {
	if freeBytes == nil {
		freeBytes = store.FreeBytes
	}
	return selfupdate.New(selfupdate.Options{
		SocketPath: socketPath, SelfID: self.ContainerID, MountInfo: self.MountInfo, InContainer: self.InContainer, OtherUser: self.OtherUser,
		DataDir: dataDir, Target: releases.Target, RunningVersion: buildinfo.Get().Version,
		DatabaseSize: databaseSize, FreeBytes: freeBytes,
		Busy: func(context.Context) ([]selfupdate.Busy, error) { return busy(), nil },
		Log:  log,
	})
}

// buildUpdateDriver makes what starts a one-click update of this server, on the parts of o, and carries it on once the
// server has closed. It makes no request. The version is the one this server reports, as for the reader of the install.
func buildUpdateDriver(o driver.Options) *driver.Driver {
	o.RunningVersion = buildinfo.Get().Version
	return driver.New(o)
}
