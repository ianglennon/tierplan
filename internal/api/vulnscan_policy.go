// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/internal/vulnscan"
)

// The scan policy (Phase 32, D-17, D-22, D-23, D-24): the instance defaults with the queue caps, and each environment's
// overrides with share_results. Every save is validated, versioned, permission-checked per field and audited on the
// transaction that writes it, and a committed change is pushed to the running service through VulnScanDeps.Changed.

// targetVulnScan is the audit target of a change of the instance defaults.
const targetVulnScan = "vulnscan"

// VulnScanDefaultsBody is the instance's scan defaults, the queue caps and the version a save must send back. It is the
// answer of GET and the body of PUT /api/settings/vulns/scan: the defaults are what every environment follows, so
// none of the fields can be left out.
type VulnScanDefaultsBody struct {
	Enabled            bool   `json:"enabled" doc:"Whether scheduled scanning is on for an environment that does not set this itself. A person can still scan one image by hand"`
	Schedule           string `json:"schedule" minLength:"1" maxLength:"100" doc:"A five-field cron expression that fires no more often than every hour, read in the server's time zone"`
	SchedulePreset     string `json:"schedulePreset" enum:"hourly,every_6h,daily,weekly,custom" doc:"The preset the schedule came from, shown on the page; custom for one written by hand"`
	MemoryBytes        int64  `json:"memoryBytes" minimum:"0" doc:"The most memory a scan may use, in bytes. It only lowers the agent's own ceiling; 0 means no lowering"`
	NanoCPUs           int64  `json:"nanoCpus" minimum:"0" doc:"The most CPU a scan may use, in billionths of a CPU. It only lowers the agent's own ceiling; 0 means no lowering"`
	MaxImageBytes      int64  `json:"maxImageBytes" minimum:"0" doc:"The largest image a scan accepts, in bytes. It only lowers the agent's own ceiling; 0 means no lowering"`
	BudgetSeconds      int64  `json:"budgetSeconds" minimum:"0" doc:"How many seconds one scan may take. It only lowers the agent's own ceiling; 0 means no lowering"`
	EnvCap             int    `json:"envCap" minimum:"1" maximum:"16" doc:"How many scans run at once in one environment, 1 to 16"`
	GlobalCap          int    `json:"globalCap" minimum:"1" maximum:"16" doc:"How many scans run at once in all environments together, 1 to 16"`
	RematchConcurrency int    `json:"rematchConcurrency" minimum:"1" maximum:"8" doc:"How many re-matches against a newer vulnerability DB run at once, 1 to 8"`
	Version            int64  `json:"version" minimum:"1" doc:"How many times the defaults were saved, starting at 1. Send it back with a save: a save made against any other version is 409 settings_changed"`
}

// defaults is the body as the policy store takes it.
func (b VulnScanDefaultsBody) defaults() vulnscan.Defaults {
	return vulnscan.Defaults{
		Enabled: b.Enabled, Schedule: b.Schedule, Preset: b.SchedulePreset,
		Limits: vulnscan.Limits{MemoryBytes: b.MemoryBytes, NanoCPUs: b.NanoCPUs, MaxImageBytes: b.MaxImageBytes, BudgetSeconds: b.BudgetSeconds},
		EnvCap: b.EnvCap, GlobalCap: b.GlobalCap, RematchConcurrency: b.RematchConcurrency,
	}
}

func vulnScanDefaultsBody(d vulnscan.Defaults, version int64) VulnScanDefaultsBody {
	return VulnScanDefaultsBody{
		Enabled: d.Enabled, Schedule: d.Schedule, SchedulePreset: presetName(d.Preset),
		MemoryBytes: d.Limits.MemoryBytes, NanoCPUs: d.Limits.NanoCPUs, MaxImageBytes: d.Limits.MaxImageBytes, BudgetSeconds: d.Limits.BudgetSeconds,
		EnvCap: d.EnvCap, GlobalCap: d.GlobalCap, RematchConcurrency: d.RematchConcurrency, Version: version,
	}
}

// VulnScanDefaultsOutput wraps VulnScanDefaultsBody for huma.
type VulnScanDefaultsOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         VulnScanDefaultsBody
}

// VulnScanDefaultsInput is the body of the defaults save.
type VulnScanDefaultsInput struct {
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	Body      VulnScanDefaultsBody
}

func vulnScanUnavailable() error {
	return httpx.Problem(http.StatusServiceUnavailable, "vulnscan_unavailable", "Vulnerability scanning is not running on this server.")
}

// vulnScanFailure logs a failed read or write of the policy and answers it as an internal error.
func vulnScanFailure(d VulnScanDeps, what string, err error) error {
	d.log().Error("vulnscan policy request failed", "step", what, "error", err)
	return huma.Error500InternalServerError("internal error")
}

// vulnScanPolicyProblem maps a value the policy refuses to its 422, and answers nil for any other error.
func vulnScanPolicyProblem(err error) error {
	switch {
	case errors.Is(err, vulnscan.ErrTooFrequent):
		return httpx.Problem(http.StatusUnprocessableEntity, problemScheduleTooFrequent,
			"That schedule runs more often than every "+strconv.Itoa(int(vulnscan.MinInterval.Minutes()))+" minutes. Choose a slower one.")
	case errors.Is(err, vulnscan.ErrInvalidSchedule):
		return httpx.Problem(http.StatusUnprocessableEntity, problemInvalidSchedule,
			"That is not a schedule TierPlan can use. Write five fields, such as 30 3 * * *, and give a preset only together with its schedule.")
	case errors.Is(err, vulnscan.ErrInvalidPolicy):
		return httpx.Problem(http.StatusUnprocessableEntity, problemPolicyOutOfRange,
			strings.TrimPrefix(err.Error(), vulnscan.ErrInvalidPolicy.Error()+": "))
	}
	return nil
}

// registerVulnScanPolicy registers the policy routes.
func registerVulnScanPolicy(r *httpx.Router, d VulnScanDeps) {
	httpx.Register(r, huma.Operation{
		OperationID: "getVulnScanDefaults", Method: http.MethodGet, Path: "/api/settings/vulns/scan",
		Summary: "Read the instance-wide scan defaults",
		Description: "The settings every environment's vulnerability scanning follows until the environment sets the field itself (on or off, schedule, and the limits a scan runs under), " +
			"the queue caps (envCap scans at once in one environment, globalCap everywhere, rematchConcurrency re-matches at once) and the version a save must send back. Needs settings.read, which is the instance admin's.",
		Tags: []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermSettingsRead, Scope: rbac.ScopeGlobal},
		func(ctx context.Context, _ *struct{}) (*VulnScanDefaultsOutput, error) {
			if d.Policy == nil {
				return nil, vulnScanUnavailable()
			}
			def, version, err := d.Policy.Defaults(ctx)
			if err != nil {
				return nil, vulnScanFailure(d, "read the defaults", err)
			}
			return &VulnScanDefaultsOutput{CacheControl: "no-store", Body: vulnScanDefaultsBody(def, version)}, nil
		})
	httpx.Register(r, huma.Operation{
		OperationID: "setVulnScanDefaults", Method: http.MethodPut, Path: "/api/settings/vulns/scan",
		Summary: "Change the instance-wide scan defaults",
		Description: "Replaces every default and queue cap. A change reaches every environment that follows the field and none that sets it itself. " +
			"The schedule is a five-field cron expression that fires no more often than every hour (422 invalid_schedule, 422 schedule_too_frequent); the limits are not negative, envCap and globalCap are 1 to 16 and rematchConcurrency 1 to 8 (422). " +
			"version is the one read with the defaults: a save made against any other version is 409 settings_changed and names who saved last. " +
			"A save that changes nothing answers 200 and writes nothing. A change that turns scanning off cancels the scans that are queued; one that turns it on starts a first pass. " +
			"Needs settings.write, which is the instance admin's. A change is audited as vuln.scan_defaults_changed with the old and new value of every changed field.",
		Tags: []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermSettingsWrite, Scope: rbac.ScopeGlobal},
		func(ctx context.Context, in *VulnScanDefaultsInput) (*VulnScanDefaultsOutput, error) {
			p := httpx.PrincipalFrom(ctx)
			if p == nil {
				return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
			}
			if d.Policy == nil || d.Store == nil || d.Audit == nil {
				return nil, vulnScanUnavailable()
			}
			body, err := setVulnScanDefaults(ctx, d, p, in)
			if err != nil {
				return nil, err
			}
			return &VulnScanDefaultsOutput{CacheControl: "no-store", Body: body}, nil
		})
}

// setVulnScanDefaults saves the defaults. The old ones are read, the new ones written and the audit row recorded in one
// transaction; a save that changes nothing writes nothing and tells the service nothing.
func setVulnScanDefaults(ctx context.Context, d VulnScanDeps, p *rbac.Principal, in *VulnScanDefaultsInput) (VulnScanDefaultsBody, error) {
	want := in.Body.defaults()
	tx, err := d.Store.Write.BeginTx(ctx, nil)
	if err != nil {
		return VulnScanDefaultsBody{}, vulnScanFailure(d, "begin", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed
	q := d.Store.Q.WithTx(tx)
	old, _, err := d.Policy.DefaultsOn(ctx, q)
	if err != nil {
		return VulnScanDefaultsBody{}, vulnScanFailure(d, "read the defaults", err)
	}
	changed, err := d.Policy.SetDefaults(ctx, q, want, in.Body.Version, p.ID, d.now())
	switch {
	case errors.Is(err, vulnscan.ErrVersionChanged):
		return VulnScanDefaultsBody{}, settingsChanged(lastVulnScanDefaultsAuthor(ctx, d, q))
	case err != nil:
		if prob := vulnScanPolicyProblem(err); prob != nil {
			return VulnScanDefaultsBody{}, prob
		}
		return VulnScanDefaultsBody{}, vulnScanFailure(d, "save the defaults", err)
	}
	if changed {
		if err := d.Audit.RecordTx(ctx, tx, audit.Entry{
			Actor: p.AuditActor(), Action: audit.ActionVulnScanDefaultsChanged, TargetType: targetVulnScan, TargetID: targetVulnScan,
			Result: audit.ResultSuccess, IP: httpx.ClientIP(ctx), UserAgent: in.UserAgent, Details: changedVulnScanDefaults(old, want),
		}); err != nil {
			return VulnScanDefaultsBody{}, vulnScanFailure(d, "audit", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return VulnScanDefaultsBody{}, vulnScanFailure(d, "commit", err)
	}
	if changed {
		d.changed(ctx)
	}
	def, version, err := d.Policy.Defaults(ctx)
	if err != nil {
		return VulnScanDefaultsBody{}, vulnScanFailure(d, "read the defaults", err)
	}
	return vulnScanDefaultsBody(def, version), nil
}

// changedVulnScanDefaults is the audit details of a change of the defaults: <field>_from and <field>_to for each field
// that differs, with the same keys the environment's row uses and env_cap, global_cap and rematch_concurrency.
func changedVulnScanDefaults(old, now vulnscan.Defaults) map[string]string {
	out := map[string]string{}
	str := func(name, from, to string) {
		if from != to {
			out[name+"_from"], out[name+"_to"] = from, to
		}
	}
	num := func(name string, from, to int64) {
		str(name, strconv.FormatInt(from, 10), strconv.FormatInt(to, 10))
	}
	str("enabled", strconv.FormatBool(old.Enabled), strconv.FormatBool(now.Enabled))
	str("schedule", old.Schedule, now.Schedule)
	str("schedule_preset", presetName(old.Preset), presetName(now.Preset))
	num("memory_bytes", old.Limits.MemoryBytes, now.Limits.MemoryBytes)
	num("nano_cpus", old.Limits.NanoCPUs, now.Limits.NanoCPUs)
	num("max_image_bytes", old.Limits.MaxImageBytes, now.Limits.MaxImageBytes)
	num("budget_seconds", old.Limits.BudgetSeconds, now.Limits.BudgetSeconds)
	num("env_cap", int64(old.EnvCap), int64(now.EnvCap))
	num("global_cap", int64(old.GlobalCap), int64(now.GlobalCap))
	num("rematch_concurrency", int64(old.RematchConcurrency), int64(now.RematchConcurrency))
	return out
}

// lastVulnScanDefaultsAuthor is the display name of whoever saved the defaults last, empty when nobody did or that
// person is gone.
func lastVulnScanDefaultsAuthor(ctx context.Context, d VulnScanDeps, q *sqlc.Queries) string {
	row, err := q.GetVulnScanDefaults(ctx)
	if err != nil || row.UpdatedBy == "" {
		return ""
	}
	return userDisplayName(ctx, d.Store, map[string]string{}, row.UpdatedBy)
}
