// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"log/slog"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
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
	// Envs names the environment a result was scanned in.
	Envs *envs.Service
	// Changed is called after a policy change is committed, so the running service learns of it (the wiring points it
	// at PolicyCache.Load): turning scanning off cancels the queued items and turning it on starts a first pass.
	// Nil means nothing is told.
	Changed func(ctx context.Context)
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

// RegisterVulnScan registers the scan service routes: the policy under /api/settings/vulns/scan and
// /api/env/{envId}/vulns/scan/policy, and the read routes under /api/env/{envId}/vulns/images.
func RegisterVulnScan(r *httpx.Router, d VulnScanDeps) {
	registerVulnScanPolicy(r, d)
	registerVulnScanImages(r, d)
}
