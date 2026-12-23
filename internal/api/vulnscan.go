// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"log/slog"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/schedule"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/vulnscan"
)

// The scan service's routes (Phase 32): the policy that says when and how an environment is scanned, and the routes
// later plans add for starting a scan and reading its results. Each plan adds its own fields to VulnScanDeps and its
// own registration inside RegisterVulnScan.

// VulnScanDeps are the dependencies of the scan service routes. A route whose dependencies are nil answers 503.
type VulnScanDeps struct {
	// Store is the database the policy and the audit entry are written to.
	Store *store.Store
	// Policy keeps the instance defaults and each environment's overrides.
	Policy *vulnscan.PolicyStore
	// Checker decides the per field permissions of an environment's policy save.
	Checker *rbac.Checker
	// Audit records the changes. Required by the write routes.
	Audit *audit.Writer
	// Images reads the scan state of an environment's images; *vulnscan.Viewer is one. Nil makes the read routes 503.
	Images VulnImageReader
	// Findings reads and judges the images of every environment for the Vulnerabilities page; *vulnscan.Viewer is one. Nil makes
	// the findings route 503.
	Findings VulnFindingsReader
	// Ignores keeps the ignores of findings (D-14, D-15). Nil makes the ignore routes 503.
	Ignores *vulnscan.IgnoreStore
	// Alerts keeps the raise-once ledger's mutes, which the mute routes write (D-16b). Nil makes them 503.
	Alerts *vulnscan.AlertStore
	// AlertsChanged is called after a committed change of an ignore, with the environment it concerns or "" for an
	// ignore of every environment, so the bell ledger is reconciled (D-16). Nil means nothing is told.
	AlertsChanged func(envID string)
	// Envs names the environment a result was scanned in.
	Envs *envs.Service
	// OnDemand starts the scans a person asks for; *vulnscan.OnDemand is one. Nil makes the start route 503.
	OnDemand VulnScanStarter
	// Jobs is the hub the scans run in, read by the job routes. Nil makes them 503.
	Jobs *jobs.Hub
	// Starts is what the start routes share: the start takes wait=true through it. Nil leaves the wait nothing to wait on.
	Starts *JobStarts
	// Heartbeat is how often an idle stream gets a ping, MaxLifetime the longest one stream lives and MaxStreamsPerUser how
	// many scan streams one person may hold open. Zero takes the defaults.
	Heartbeat, MaxLifetime time.Duration
	MaxStreamsPerUser      int
	// Changed is called after a policy change is committed, so the running service learns of it (the wiring points it
	// at PolicyCache.Load): turning scanning off cancels the queued items and turning it on starts a first pass.
	// Nil means nothing is told.
	Changed func(ctx context.Context)
	// Location is the time zone the periodic scans run in, which the schedule preview and the policy bodies name. Nil means UTC.
	Location *time.Location
	// Now is the clock changes are stamped with. Nil means time.Now.
	Now func() time.Time
	// Log receives server-side failures. Nil means slog.Default().
	Log *slog.Logger
}

func (d VulnScanDeps) now() time.Time {
	if d.Now != nil {
		return d.Now().UTC()
	}
	return time.Now().UTC()
}

// location is the zone the periodic scans run in; UTC when none is wired.
func (d VulnScanDeps) location() *time.Location {
	if d.Location != nil {
		return d.Location
	}
	return time.UTC
}

// zoneName is the name of the zone the periodic scans run in, as the policy bodies say it.
func (d VulnScanDeps) zoneName() string { return schedule.ZoneName(d.location(), d.now()) }

func (d VulnScanDeps) log() *slog.Logger {
	if d.Log != nil {
		return d.Log
	}
	return slog.Default()
}

// changed tells the running service that the policy changed.
func (d VulnScanDeps) changed(ctx context.Context) {
	if d.Changed != nil {
		d.Changed(ctx)
	}
}

// alertsChanged tells the ledger that the ignores of envID changed ("" for every environment).
func (d VulnScanDeps) alertsChanged(envID string) {
	if d.AlertsChanged != nil {
		d.AlertsChanged(envID)
	}
}

// RegisterVulnScan registers the scan service routes: the policy under /api/settings/vulns/scan and
// /api/env/{envId}/vulns/scan/policy, the read routes under /api/env/{envId}/vulns/images, the cross-environment findings under /api/vulns/findings, and the on-demand scan
// routes under /api/env/{envId}/vulns/scan.
func RegisterVulnScan(r *httpx.Router, d VulnScanDeps) {
	registerVulnScanPolicy(r, d)
	registerVulnScanImages(r, d)
	registerVulnFindings(r, d)
	registerVulnScanJobs(r, d)
	registerVulnIgnores(r, d)
	registerVulnAlertMutes(r, d)
}
