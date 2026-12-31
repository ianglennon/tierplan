// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// The background work of the server is started here and nowhere else, so that none of it can slip past a server that
// may only look (D-14): the observers, which look at hosts or write to TierPlan's own database, and the workers, which
// reach a host or an outside service or remove something (D-12). What a loop does decides which it is. Each loop ends
// with bg, and Close waits for all of them.

package server

import (
	"context"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/backup"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/gitsync"
	"github.com/ianglennon/tierplan/internal/ingressdeploy"
	"github.com/ianglennon/tierplan/internal/instance"
	"github.com/ianglennon/tierplan/internal/janitor"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/internal/release"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/updates"
)

// backgroundDeps is what the loops are started with that the Server does not keep.
type backgroundDeps struct {
	watcher                             *instance.Watcher
	anonAudit, agentAudit, ingressAudit *auth.AuditThrottle
	addressSpaces                       *envs.AddressSpaces
	certClock                           stackops.Clock
	certs                               *certSource
	installer                           *acmeInstaller
	ingressDeploy                       *ingressdeploy.Service
	backups                             *backup.Scheduler
	jobStore                            *jobstore.Store
	janitor                             *janitor.Scheduler
	updates                             *updates.Scheduler
	updateRecovery                      *updates.Recovery
	// rollout is nil for a server that can never be updated to a release (D-05).
	rollout *rollout.Coordinator
	// The schedulers a test keeps from starting.
	noReleaseSched, noJanitorSched, noUpdateSched bool
}

// startObservers starts what keeps the pages of this server filled: the monitors of the environments and what reads
// through them, the watcher of the settings and the writers of audit rows and last uses. They send an engine reads only,
// and a server on probation runs them (D-13, D-67). The error is that of the environment monitors.
func (s *Server) startObservers(bg context.Context, d backgroundDeps) error {
	// A setting another store handle wrote, such as a restore or a CLI user command, is applied here
	// within one poll, so the redirect gate, the cookie scope and the Origin check follow it without
	// a restart. The watcher only reloads the instance's cached values: it pushes no address to
	// agents, and connected agents stay valid because the hub compares the audience without the
	// scheme.
	s.background.Go(func() { d.watcher.Run(bg) })
	// Suppressed anonymous refusals are written every minute, and once more when
	// bg ends, which is before Close shuts the database.
	s.background.Go(func() { d.anonAudit.Run(bg, time.Minute) })
	s.background.Go(func() { s.refusals.Run(bg, 10*time.Second) })
	// Personal tokens' last uses are written once a minute, and once more when bg ends.
	s.background.Go(func() { s.tokenUsage.Run(bg, time.Minute) })
	s.background.Go(func() { d.agentAudit.Run(bg, time.Minute) })
	s.background.Go(func() { d.ingressAudit.Run(bg, time.Minute) })
	s.background.Go(func() { s.broker.Run(bg) })
	s.background.Go(func() { s.clusters.Run(bg) })
	// Every environment's address space and orphan list are read every minute and after network, container
	// and service events, so the overview, the health and the last-seen times of networks stay current
	// when nobody has the page open (D-09).
	s.background.Go(func() { d.addressSpaces.Run(bg) })
	// After a rollback the helper can still say that it failed; this reads result.json until the helper is gone, and
	// does nothing for every other start (D-36).
	s.background.Go(func() { s.update.follow(bg, s.update.start) })
	// Monitoring resumes for the environments an admin already added. The
	// monitors live as long as bg, and Close waits for them.
	return s.envs.StartAll(bg)
}

// startWorkers starts everything else: what reaches a host or an outside service, or removes something. A server on
// probation starts none of it until the update is final (D-12). It comes after startObservers, so the environments are
// already being watched: the drift check and the holder watch of the scans remember those announced before they start,
// and an image update that a restart left half done is put back last.
func (s *Server) startWorkers(bg context.Context, d backgroundDeps) {
	// The nightly audit.Prune runs in this process for as long as the server does.
	s.background.Go(func() { audit.RunNightly(bg, s.audit, s.cfg.AuditRetentionDays, s.log) })
	// A renewed self-signed certificate and a replaced cert-file pair are picked up here, off
	// the handshake path, so a handshake never waits on the disk.
	s.background.Go(func() { runCertRefresh(bg, d.certClock, d.certs) })
	// From now on a Let's Encrypt install or a fallback waits for the proxies to trust it; the one at start did not,
	// because nothing was rendered or pushed yet. The wait ends with the server.
	d.installer.waitIn(bg)
	// Renewals, the expiry fallback and the resume of an open order run on the ACME clock.
	s.background.Go(func() { s.acme.Run(bg) })
	// The per-hostname certificates are ordered and renewed by their own manager, on the same clock.
	s.background.Go(func() { s.ingressCerts.Run(bg) })
	// The ingress reconciler renders every environment's bundle and keeps it current until the server stops.
	s.background.Go(func() { s.ingressRecon.Run(bg) })
	// The ensure loop keeps the switched-on ingress objects as this server wants them; a restored install is paused until an Admin
	// resumes. A node that was away when ingress was switched off has its certificate cache wiped as soon as its agent connects.
	// RunVIPReader, the last of them, reads each node's keepalived log through its agent every few seconds, so a move is seen and stored.
	for _, loop := range ingressDeployLoops(d.ingressDeploy) {
		s.background.Go(func() { loop.Run(bg) })
	}
	// The ingress hub pushes each environment's changed bundle to its nodes until the server stops.
	s.background.Go(func() { s.ingressHub.Run(bg) })
	// The rollout of an update of TierPlan is carried out here, over the loops above, once the start has settled it (D-06,
	// D-29).
	if d.rollout != nil {
		s.background.Go(func() { d.rollout.Run(bg) })
	}
	// The Strict-Transport-Security header, which Build decided before anything is served, is decided again on every
	// certificate install and every minute.
	s.background.Go(func() { s.hsts.Run(bg) })
	// Scheduled backups wait for the next instant the saved schedule names.
	s.background.Go(func() { d.backups.Run(bg) })
	// Expired sessions are refused on lookup; this hourly sweep only keeps the table small.
	s.background.Go(func() { auth.RunSessionCleanup(bg, s.store, s.cfg.SessionIdleTimeout, nil) })
	// The record of jobs was purged as the server was built; this keeps it within its limits.
	s.background.Go(func() { d.jobStore.RunPurge(bg) })
	// The vulnerability DB is mirrored every interval of its settings while scanning is in use, and on request (D-13).
	s.background.Go(func() { s.vulnDB.sched.Run(bg) })
	// The release check makes the rounds that are asked for, one at a time, and ends with the server.
	s.background.Go(func() { s.releases.Run(bg) })
	// A release build looks for newer releases by itself, every 6 hours while the check is on (D-02).
	// A build that never checks has no scheduler, and so no timer (D-01).
	if !d.noReleaseSched && s.releases.Checks() {
		releaseSched := &release.Scheduler{Service: s.releases}
		s.background.Go(func() { releaseSched.Run(bg) })
	}
	// The scan service plans and runs the queued scans, the scheduler submits each environment's daily pass, the re-match
	// loop follows each promoted DB and the sweep drops what no node has held for 30 days; all end with bg (D-14, D-25).
	s.scans.start(bg, s.background.Go)
	// Every environment's janitor runs at its slot, daily at 03:00 server time by default (JAN-01).
	if !d.noJanitorSched {
		s.background.Go(func() { d.janitor.Run(bg) })
	}
	// Every environment's images are checked for updates every 6 hours by default, server time (IMG-04).
	if !d.noUpdateSched {
		s.background.Go(func() { d.updates.Run(bg) })
	}
	// Git stacks are checked against their repositories on their interval, for as long as the server runs (D-14).
	s.background.Go(func() { s.gitSync.RunPoller(bg, gitsync.PollerDeps{Clock: stackops.RealClock()}) })
	// The mirrors of those repositories are a cache: the ones whose repository is gone, that nothing has used for
	// 14 days or that grew past 2 GiB are removed once a day, and made again on their next use (D-08).
	s.background.Go(func() { s.gitSync.RunMirrorGC(bg, gitsync.GCDeps{Clock: stackops.RealClock()}) })
	// The drift check was announced every environment from when it was wired, and checks those it remembers from here.
	s.drift.Start(bg)
	// The environments are being watched, so what a restart left half done can be put back (an offline one is tried again later).
	s.background.Go(func() { d.updateRecovery.Run(bg) })
}

// startHeld runs what a server runs only while it holds every change: it waits for the result of the update and looks
// after the helper meanwhile, writing to nothing but the helper's container and the restart policy of its own. Once the
// result is told and the rollout settled it starts the workers and lifts the hold, in this order (D-34, D-39). The rollout
// opens nothing before the hold is lifted. The start
// of jobs is released before the workers, whose first round can start one; nobody else can ask for one before the hold
// is lifted.
func (s *Server) startHeld(bg context.Context, d backgroundDeps) {
	s.background.Go(func() {
		st, ended := s.update.await(bg)
		if !ended {
			return
		}
		s.update.goOn(func() {
			s.jobs.ReleaseStarts()
			s.startWorkers(bg, d)
			s.update.reached("workers")
			s.hold.Lift()
			// Hosts were refused until now, so their time to come back starts here.
			d.rollout.HostsMayConnect()
			s.update.reached("lifted")
		})
		s.update.follow(bg, st)
	})
}
