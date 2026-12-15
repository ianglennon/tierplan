// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/schedule"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/internal/vulns"
	"github.com/ianglennon/tierplan/internal/vulnscan"
)

// The scan policy (Phase 32, D-17, D-22, D-23, D-24): the instance defaults with the queue caps, and each environment's
// overrides with share_results. Every save is validated, versioned, permission-checked per field and audited on the
// transaction that writes it, and a committed change is pushed to the running service through VulnScanDeps.Changed.

// The two refusals of a save that turns blocking on where it could not run (D-02, D-03).
const (
	problemBlockingNeedsScanning = "blocking_needs_scanning"
	problemBlockingNeedsAgent    = "blocking_needs_agent"
)

// targetVulnScan is the audit target of a change of the instance defaults.
const targetVulnScan = "vulnscan"

// VulnScanDefaultsBody is the instance's scan defaults, the queue caps and the version a save must send back. It is the
// answer of GET and the body of PUT /api/settings/vulns/scan: the defaults are what every environment follows, so
// none of the fields can be left out.
type VulnScanDefaultsBody struct {
	Enabled            bool    `json:"enabled" doc:"Whether scheduled scanning is on for an environment that does not set this itself. A person can still scan one image by hand"`
	Schedule           string  `json:"schedule" minLength:"1" maxLength:"100" doc:"A five-field cron expression that fires no more often than every hour, read in the server's time zone"`
	SchedulePreset     string  `json:"schedulePreset" enum:"hourly,every_6h,daily,weekly,custom" doc:"The preset the schedule came from, shown on the page; custom for one written by hand"`
	MemoryBytes        int64   `json:"memoryBytes" minimum:"0" doc:"The most memory a scan may use, in bytes. It only lowers the agent's own ceiling; 0 means no lowering"`
	NanoCPUs           int64   `json:"nanoCpus" minimum:"0" doc:"The most CPU a scan may use, in billionths of a CPU. It only lowers the agent's own ceiling; 0 means no lowering"`
	MaxImageBytes      int64   `json:"maxImageBytes" minimum:"0" doc:"The largest image a scan accepts, in bytes. It only lowers the agent's own ceiling; 0 means no lowering"`
	BudgetSeconds      int64   `json:"budgetSeconds" minimum:"0" maximum:"86400" doc:"How many seconds one scan may take, 0 to 86400 (24 hours). It only lowers the agent's own ceiling; 0 means no lowering"`
	EnvCap             int     `json:"envCap" minimum:"1" maximum:"16" doc:"How many scans run at once in one environment, 1 to 16"`
	GlobalCap          int     `json:"globalCap" minimum:"1" maximum:"16" doc:"How many scans run at once in all environments together, 1 to 16"`
	RematchConcurrency int     `json:"rematchConcurrency" minimum:"1" maximum:"8" doc:"How many re-matches against a newer vulnerability DB run at once, 1 to 8"`
	NotifyMin          float64 `json:"notifyMin" minimum:"0.1" maximum:"10" doc:"The CVSS score from which a finding raises the bell, 0.1 to 10.0 with one decimal. A finding counts at this score and above. An environment follows it until it sets its own"`
	BlockMin           float64 `json:"blockMin" minimum:"0.1" maximum:"10" doc:"The CVSS score from which a finding blocks a deploy, 0.1 to 10.0 with one decimal. A finding counts at this score and above. It does not depend on notifyMin"`
	BlockEnabled       bool    `json:"blockEnabled" doc:"Whether a finding at or above blockMin refuses a deploy or an update in an environment that does not set this itself. Off by default. It only applies where scanning is on and the environment has an agent"`
	OverrideAllowed    bool    `json:"overrideAllowed" doc:"Whether a person with vulns.override may deploy or update anyway with a reason in an environment that does not set this itself. On by default"`
	Version            int64   `json:"version" minimum:"1" doc:"How many times the defaults were saved, starting at 1. Send it back with a save: a save made against any other version is 409 settings_changed"`
	Timezone           string  `json:"timezone,omitempty" readOnly:"true" doc:"The server's time zone, which the periodic scans and the schedule are read in. Read only: a save ignores it"`
}

// thresholdTolerance is how far a threshold in a body may be from a multiple of 0.1 and still be that multiple: it
// absorbs the float noise of a client that computed the score (7.000000001 is 70 tenths), and refuses 7.05.
const thresholdTolerance = 1e-6

// thresholdTenths converts a threshold from a body to tenths of a CVSS point. It refuses a value that is not within
// thresholdTolerance of a multiple of 0.1 from 0.1 to 10.0.
func thresholdTenths(v float64) (int, bool) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	t := math.Round(v * 10)
	if math.Abs(v-t/10) > thresholdTolerance || !vulns.ValidThreshold(int(t)) {
		return 0, false
	}
	return int(t), true
}

// thresholdProblem is the 422 of a threshold that is not a score from 0.1 to 10.0 with one decimal.
func thresholdProblem() error {
	return httpx.Problem(http.StatusUnprocessableEntity, problemPolicyOutOfRange, "A threshold is a CVSS score from 0.1 to 10.0 with one decimal.")
}

// thresholdText is a threshold in tenths as the score it is, "7.0", the form the audit rows keep.
func thresholdText(tenths int) string { return fmt.Sprintf("%d.%d", tenths/10, tenths%10) }

// defaults is the body as the policy store takes it, or the 422 of a threshold it cannot take.
func (b VulnScanDefaultsBody) defaults() (vulnscan.Defaults, error) {
	notify, okN := thresholdTenths(b.NotifyMin)
	block, okB := thresholdTenths(b.BlockMin)
	if !okN || !okB {
		return vulnscan.Defaults{}, thresholdProblem()
	}
	return vulnscan.Defaults{
		Enabled: b.Enabled, Schedule: b.Schedule, Preset: b.SchedulePreset,
		Limits: vulnscan.Limits{MemoryBytes: b.MemoryBytes, NanoCPUs: b.NanoCPUs, MaxImageBytes: b.MaxImageBytes, BudgetSeconds: b.BudgetSeconds},
		EnvCap: b.EnvCap, GlobalCap: b.GlobalCap, RematchConcurrency: b.RematchConcurrency,
		Thresholds:   vulns.Thresholds{NotifyMin: notify, BlockMin: block},
		BlockEnabled: b.BlockEnabled, OverrideAllowed: b.OverrideAllowed,
	}, nil
}

func vulnScanDefaultsBody(d vulnscan.Defaults, version int64) VulnScanDefaultsBody {
	return VulnScanDefaultsBody{
		Enabled: d.Enabled, Schedule: d.Schedule, SchedulePreset: presetName(d.Preset),
		MemoryBytes: d.Limits.MemoryBytes, NanoCPUs: d.Limits.NanoCPUs, MaxImageBytes: d.Limits.MaxImageBytes, BudgetSeconds: d.Limits.BudgetSeconds,
		EnvCap: d.EnvCap, GlobalCap: d.GlobalCap, RematchConcurrency: d.RematchConcurrency, Version: version,
		NotifyMin: float64(d.Thresholds.NotifyMin) / 10, BlockMin: float64(d.Thresholds.BlockMin) / 10,
		BlockEnabled: d.BlockEnabled, OverrideAllowed: d.OverrideAllowed,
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
	// An environment that cannot be read now (pending, offline, revoked) is the standard not-online answer of the
	// environment's routes, not a server fault.
	var down envs.ErrNotOnline
	if errors.As(err, &down) {
		return notOnlineProblem(down)
	}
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
	registerVulnScanEnvPolicy(r, d)
	registerVulnSchedulePreview(r, d)
	httpx.Register(r, huma.Operation{
		OperationID: "getVulnScanDefaults", Method: http.MethodGet, Path: "/api/settings/vulns/scan",
		Summary: "Read the instance-wide scan defaults",
		Description: "The settings every environment's vulnerability scanning follows until the environment sets the field itself (on or off, schedule, and the limits a scan runs under), " +
			"the queue caps (envCap scans at once in one environment, globalCap everywhere, rematchConcurrency re-matches at once), the notify and block thresholds (notifyMin and blockMin, CVSS scores), the gate switches (blockEnabled and overrideAllowed) and the version a save must send back. Needs settings.read, which is the instance admin's.",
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
			body := vulnScanDefaultsBody(def, version)
			body.Timezone = d.zoneName()
			return &VulnScanDefaultsOutput{CacheControl: "no-store", Body: body}, nil
		})
	httpx.Register(r, huma.Operation{
		OperationID: "setVulnScanDefaults", Method: http.MethodPut, Path: "/api/settings/vulns/scan",
		Summary: "Change the instance-wide scan defaults",
		Description: "Replaces every default and queue cap. A change reaches every environment that follows the field and none that sets it itself. " +
			"The schedule is a five-field cron expression that fires no more often than every hour (422 invalid_schedule, 422 schedule_too_frequent); the limits are not negative, envCap and globalCap are 1 to 16 and rematchConcurrency 1 to 8 (422). " +
			"version is the one read with the defaults: a save made against any other version is 409 settings_changed and names who saved last. " +
			"A save that changes nothing answers 200 and writes nothing. A change that turns scanning off cancels the scans that are queued; one that turns it on starts a first pass. " +
			"notifyMin and blockMin are CVSS scores from 0.1 to 10.0 with one decimal (422 policy_out_of_range); a finding counts at its score and above, and the two do not depend on each other. " +
			"Both are required since this release, like every other field of this full replace: a client built before them that leaves them out gets 422, which is a breaking change of the 0.x API, because a default threshold silently reset by an old client would be worse. " +
			"blockEnabled (off by default) and overrideAllowed (on by default) are the gate switches every environment follows until it sets its own; they are required for the same reason, and a change of either is in the vuln.scan_defaults_changed row as block_enabled and override_allowed with the old and new value. " +
			"Needs settings.write, which is the instance admin's. A change is audited as vuln.scan_defaults_changed with the old and new value of every changed field other than the thresholds, and a change of a threshold as vuln.thresholds_changed with the old and new score; a save that changes both writes both.",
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
	want, err := in.Body.defaults()
	if err != nil {
		return VulnScanDefaultsBody{}, err
	}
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
		// A save that changed only thresholds writes no scan_defaults_changed row, and one that changed both writes both.
		for _, row := range []struct {
			action  string
			details map[string]string
		}{
			{audit.ActionVulnScanDefaultsChanged, changedVulnScanDefaults(old, want)},
			{audit.ActionVulnThresholdsChanged, changedVulnThresholds(old, want)},
		} {
			if len(row.details) == 0 {
				continue
			}
			if err := d.Audit.RecordTx(ctx, tx, audit.Entry{
				Actor: p.AuditActor(), Action: row.action, TargetType: targetVulnScan, TargetID: targetVulnScan,
				Result: audit.ResultSuccess, IP: httpx.ClientIP(ctx), UserAgent: in.UserAgent, Details: row.details,
			}); err != nil {
				return VulnScanDefaultsBody{}, vulnScanFailure(d, "audit", err)
			}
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
	body := vulnScanDefaultsBody(def, version)
	body.Timezone = d.zoneName()
	return body, nil
}

// changedVulnScanDefaults is the audit details of a change of the defaults: <field>_from and <field>_to for each field
// that differs, with the same keys the environment's row uses and env_cap, global_cap, rematch_concurrency, block_enabled and override_allowed.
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
	str("block_enabled", strconv.FormatBool(old.BlockEnabled), strconv.FormatBool(now.BlockEnabled))
	str("override_allowed", strconv.FormatBool(old.OverrideAllowed), strconv.FormatBool(now.OverrideAllowed))
	return out
}

// changedVulnThresholds is the audit details of a change of the default thresholds: notify_min_from and notify_min_to,
// block_min_from and block_min_to, for the thresholds that differ.
func changedVulnThresholds(old, now vulnscan.Defaults) map[string]string {
	out := map[string]string{}
	if old.Thresholds.NotifyMin != now.Thresholds.NotifyMin {
		out["notify_min_from"], out["notify_min_to"] = thresholdText(old.Thresholds.NotifyMin), thresholdText(now.Thresholds.NotifyMin)
	}
	if old.Thresholds.BlockMin != now.Thresholds.BlockMin {
		out["block_min_from"], out["block_min_to"] = thresholdText(old.Thresholds.BlockMin), thresholdText(now.Thresholds.BlockMin)
	}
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

// VulnScanEffective is the policy an environment follows now: each of its overrides, or the instance default where the
// override is null.
type VulnScanEffective struct {
	Enabled         bool    `json:"enabled" doc:"Whether scheduled scanning is on for the environment. A person can still scan one image by hand"`
	Schedule        string  `json:"schedule" doc:"The five-field cron expression, read in the server's time zone"`
	SchedulePreset  string  `json:"schedulePreset" enum:"hourly,every_6h,daily,weekly,custom" doc:"The preset the schedule came from; custom for one written by hand"`
	ShareResults    bool    `json:"shareResults" doc:"Whether this environment's results may be shared with other environments. On unless set off"`
	MemoryBytes     int64   `json:"memoryBytes" minimum:"0" doc:"The most memory a scan may use, in bytes; 0 means no lowering of the agent's ceiling"`
	NanoCPUs        int64   `json:"nanoCpus" minimum:"0" doc:"The most CPU a scan may use, in billionths of a CPU; 0 means no lowering"`
	MaxImageBytes   int64   `json:"maxImageBytes" minimum:"0" doc:"The largest image a scan accepts, in bytes; 0 means no lowering"`
	BudgetSeconds   int64   `json:"budgetSeconds" minimum:"0" maximum:"86400" doc:"How many seconds one scan may take, 0 to 86400; 0 means no lowering"`
	NotifyMin       float64 `json:"notifyMin" doc:"The CVSS score from which a finding raises the bell in this environment, from the environment's own value or the instance default"`
	BlockMin        float64 `json:"blockMin" doc:"The CVSS score from which a finding blocks a deploy in this environment, from the environment's own value or the instance default"`
	NotifyMinOrigin string  `json:"notifyMinOrigin" enum:"global,environment" doc:"Where notifyMin comes from: the instance default (global) or this environment's own value (environment)"`
	BlockMinOrigin  string  `json:"blockMinOrigin" enum:"global,environment" doc:"Where blockMin comes from: the instance default (global) or this environment's own value (environment)"`

	BlockEnabled          bool   `json:"blockEnabled" doc:"Whether a finding at or above blockMin refuses a deploy or an update here, from the environment's own value or the instance default. This is the stored switch: it stays on while scanning is off, and blocking says whether it applies"`
	OverrideAllowed       bool   `json:"overrideAllowed" doc:"Whether a person with vulns.override may deploy or update anyway with a reason, from the environment's own value or the instance default"`
	BlockEnabledOrigin    string `json:"blockEnabledOrigin" enum:"global,environment" doc:"Where blockEnabled comes from: the instance default (global) or this environment's own value (environment)"`
	OverrideAllowedOrigin string `json:"overrideAllowedOrigin" enum:"global,environment" doc:"Where overrideAllowed comes from: the instance default (global) or this environment's own value (environment)"`
	Blocking              bool   `json:"blocking" doc:"Whether the gate refuses here now: blockEnabled and scanning are both on. Turning scanning off while blockEnabled is on keeps blockEnabled and makes this false"`
}

// VulnScanEnvPolicyBody is the scan policy of an environment: the overrides it sets itself (null follows the instance
// default), the policy that applies and the version a save must send back.
type VulnScanEnvPolicyBody struct {
	EnvID           string            `json:"envId" doc:"The environment ID"`
	Enabled         *bool             `json:"enabled" nullable:"true" doc:"The environment's own on or off. Null follows the instance default"`
	Schedule        *string           `json:"schedule" nullable:"true" doc:"The environment's own cron expression. Null follows the instance default"`
	SchedulePreset  *string           `json:"schedulePreset" nullable:"true" enum:"hourly,every_6h,daily,weekly,custom" doc:"The preset the environment's own schedule came from. Null while the schedule is null"`
	ShareResults    *bool             `json:"shareResults" nullable:"true" doc:"The environment's own choice whether its results are shared with other environments. Null means shared"`
	MemoryBytes     *int64            `json:"memoryBytes" nullable:"true" doc:"The environment's own memory limit in bytes. Null follows the instance default"`
	NanoCPUs        *int64            `json:"nanoCpus" nullable:"true" doc:"The environment's own CPU limit in billionths of a CPU. Null follows the instance default"`
	MaxImageBytes   *int64            `json:"maxImageBytes" nullable:"true" doc:"The environment's own largest image in bytes. Null follows the instance default"`
	BudgetSeconds   *int64            `json:"budgetSeconds" nullable:"true" doc:"The environment's own time budget of a scan in seconds. Null follows the instance default"`
	NotifyMin       *float64          `json:"notifyMin" nullable:"true" doc:"The environment's own notify threshold, a CVSS score from 0.1 to 10.0. Null follows the instance default"`
	BlockMin        *float64          `json:"blockMin" nullable:"true" doc:"The environment's own block threshold, a CVSS score from 0.1 to 10.0. Null follows the instance default"`
	BlockEnabled    *bool             `json:"blockEnabled" nullable:"true" doc:"The environment's own choice whether a finding at or above blockMin refuses a deploy or an update. Null follows the instance default"`
	OverrideAllowed *bool             `json:"overrideAllowed" nullable:"true" doc:"The environment's own choice whether a person with vulns.override may deploy anyway with a reason. Null follows the instance default"`
	Version         int64             `json:"version" minimum:"0" doc:"How many times this environment's overrides were saved, 0 while they never were. Send it back with a save: a save made against any other version is 409 settings_changed"`
	Timezone        string            `json:"timezone" doc:"The server's time zone, which the periodic scans and the schedule are read in"`
	Effective       VulnScanEffective `json:"effective" doc:"The policy that applies: each override, or the instance default where it is null"`
}

// VulnScanEnvPolicyOutput wraps VulnScanEnvPolicyBody for huma.
type VulnScanEnvPolicyOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         VulnScanEnvPolicyBody
}

// VulnScanEnvPolicyRequest is the body of PUT /api/env/{envId}/vulns/scan/policy: the version read and the
// environment's own value for each field, or null (or left out) to follow the instance default.
type VulnScanEnvPolicyRequest struct {
	Enabled         *bool    `json:"enabled,omitempty" nullable:"true" doc:"Whether scheduled scanning is on. Needs vulns.toggle on the environment. Null follows the instance default"`
	Schedule        *string  `json:"schedule,omitempty" nullable:"true" maxLength:"100" doc:"A five-field cron expression that fires no more often than every hour. Needs vulns.schedule on the environment. Null follows the instance default"`
	SchedulePreset  *string  `json:"schedulePreset,omitempty" nullable:"true" enum:"hourly,every_6h,daily,weekly,custom" doc:"The preset the schedule came from. Needs a schedule; custom when null with a schedule. Needs vulns.schedule on the environment"`
	ShareResults    *bool    `json:"shareResults,omitempty" nullable:"true" doc:"Whether this environment's results may be shared with other environments. Needs vulns.share, which is the instance admin's. Null means shared"`
	MemoryBytes     *int64   `json:"memoryBytes,omitempty" nullable:"true" minimum:"0" doc:"The most memory a scan may use, in bytes. Needs vulns.schedule on the environment. Null follows the instance default"`
	NanoCPUs        *int64   `json:"nanoCpus,omitempty" nullable:"true" minimum:"0" doc:"The most CPU a scan may use, in billionths of a CPU. Needs vulns.schedule on the environment. Null follows the instance default"`
	MaxImageBytes   *int64   `json:"maxImageBytes,omitempty" nullable:"true" minimum:"0" doc:"The largest image a scan accepts, in bytes. Needs vulns.schedule on the environment. Null follows the instance default"`
	BudgetSeconds   *int64   `json:"budgetSeconds,omitempty" nullable:"true" minimum:"0" maximum:"86400" doc:"How many seconds one scan may take, 0 to 86400 (24 hours). Needs vulns.schedule on the environment. Null follows the instance default"`
	NotifyMin       *float64 `json:"notifyMin,omitempty" nullable:"true" minimum:"0.1" maximum:"10" doc:"The CVSS score from which a finding raises the bell in this environment, 0.1 to 10.0 with one decimal. Needs vulns.policy on the environment. Null follows the instance default"`
	BlockMin        *float64 `json:"blockMin,omitempty" nullable:"true" minimum:"0.1" maximum:"10" doc:"The CVSS score from which a finding blocks a deploy in this environment, 0.1 to 10.0 with one decimal. Needs vulns.policy on the environment. Null follows the instance default"`
	BlockEnabled    *bool    `json:"blockEnabled,omitempty" nullable:"true" doc:"Whether a finding at or above blockMin refuses a deploy or an update in this environment. Needs vulns.policy on the environment. Turning it on needs scanning on (422 blocking_needs_scanning) and an agent environment (422 blocking_needs_agent). Null follows the instance default"`
	OverrideAllowed *bool    `json:"overrideAllowed,omitempty" nullable:"true" doc:"Whether a person with vulns.override may deploy or update anyway with a reason in this environment. Needs vulns.policy on the environment. Null follows the instance default"`
	Version         int64    `json:"version" minimum:"0" doc:"The version read with the policy; a save against another version is 409 settings_changed"`
}

// overrides is the request as the policy store takes it, or the 422 of a threshold it cannot take.
func (r VulnScanEnvPolicyRequest) overrides() (vulnscan.Overrides, error) {
	o := vulnscan.Overrides{
		Enabled: r.Enabled, Schedule: r.Schedule, Preset: r.SchedulePreset, ShareResults: r.ShareResults,
		MemoryBytes: r.MemoryBytes, NanoCPUs: r.NanoCPUs, MaxImageBytes: r.MaxImageBytes, BudgetSeconds: r.BudgetSeconds,
		BlockEnabled: r.BlockEnabled, OverrideAllowed: r.OverrideAllowed,
	}
	for _, t := range []struct {
		in  *float64
		out **int
	}{{r.NotifyMin, &o.NotifyMin}, {r.BlockMin, &o.BlockMin}} {
		if t.in == nil {
			continue
		}
		tenths, ok := thresholdTenths(*t.in)
		if !ok {
			return vulnscan.Overrides{}, thresholdProblem()
		}
		*t.out = &tenths
	}
	return o, nil
}

// thresholdScore is a stored threshold in tenths as the score the API shows, nil while it follows the default.
func thresholdScore(tenths *int) *float64 {
	if tenths == nil {
		return nil
	}
	v := float64(*tenths) / 10
	return &v
}

// VulnScanEnvPolicyInput is the path and body of the environment policy save.
type VulnScanEnvPolicyInput struct {
	EnvironmentPathInput
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	Body      VulnScanEnvPolicyRequest
}

func vulnScanEnvPolicyBody(envID string, def vulnscan.Defaults, o vulnscan.Overrides, version int64) VulnScanEnvPolicyBody {
	eff := vulnscan.Effective(def, o)
	b := VulnScanEnvPolicyBody{
		EnvID: envID, Enabled: o.Enabled, Schedule: o.Schedule, ShareResults: o.ShareResults,
		MemoryBytes: o.MemoryBytes, NanoCPUs: o.NanoCPUs, MaxImageBytes: o.MaxImageBytes, BudgetSeconds: o.BudgetSeconds,
		NotifyMin: thresholdScore(o.NotifyMin), BlockMin: thresholdScore(o.BlockMin),
		BlockEnabled: o.BlockEnabled, OverrideAllowed: o.OverrideAllowed,
		Version: version,
		Effective: VulnScanEffective{
			Enabled: eff.Enabled, Schedule: eff.Schedule, SchedulePreset: presetName(eff.Preset), ShareResults: eff.ShareResults,
			MemoryBytes: eff.Limits.MemoryBytes, NanoCPUs: eff.Limits.NanoCPUs, MaxImageBytes: eff.Limits.MaxImageBytes, BudgetSeconds: eff.Limits.BudgetSeconds,
			NotifyMin: float64(eff.Thresholds.NotifyMin) / 10, BlockMin: float64(eff.Thresholds.BlockMin) / 10,
			NotifyMinOrigin: eff.NotifyOrigin, BlockMinOrigin: eff.BlockOrigin,
			BlockEnabled: eff.BlockEnabled, OverrideAllowed: eff.OverrideAllowed,
			BlockEnabledOrigin: eff.BlockingOrigin, OverrideAllowedOrigin: eff.OverrideOrigin, Blocking: eff.Blocking(),
		},
	}
	if p := scanPreset(o); p != nil {
		b.SchedulePreset = p
	}
	return b
}

// scanPreset is the preset an override set stores: the one it names, custom for a schedule that names none, and nil
// while it has no schedule (a preset without one is ignored, so the two always describe one schedule).
func scanPreset(o vulnscan.Overrides) *string {
	if o.Schedule == nil {
		return nil
	}
	if o.Preset != nil {
		return o.Preset
	}
	custom := schedule.PresetCustom
	return &custom
}

// scanEnvField is one field of an environment's overrides: its name in the API, its key in the audit row, the permission
// changing it needs and its stored value as text ("default" while it follows the instance default).
type scanEnvField struct {
	name, key string
	perm      rbac.Perm
	scope     rbac.Scope
	value     func(vulnscan.Overrides) string
}

const scanFollowsDefault = "default"

func scanText[T any](v *T, text func(T) string) string {
	if v == nil {
		return scanFollowsDefault
	}
	return text(*v)
}

func scanBool(v *bool) string { return scanText(v, strconv.FormatBool) }

func scanInt(v *int64) string {
	return scanText(v, func(n int64) string { return strconv.FormatInt(n, 10) })
}

// scanEnvFields lists the fields in the order the audit row and the refusal name them. The limits and the schedule are
// one permission, the schedule's (D-23); sharing is a global one (D-03b).
var scanEnvFields = []scanEnvField{
	{"enabled", "enabled", rbac.PermVulnsToggle, rbac.ScopeEnvironment, func(o vulnscan.Overrides) string { return scanBool(o.Enabled) }},
	{"schedule", "schedule", rbac.PermVulnsSchedule, rbac.ScopeEnvironment, func(o vulnscan.Overrides) string {
		return scanText(o.Schedule, func(s string) string { return s })
	}},
	{"schedulePreset", "schedule_preset", rbac.PermVulnsSchedule, rbac.ScopeEnvironment, func(o vulnscan.Overrides) string {
		return scanText(scanPreset(o), func(s string) string { return s })
	}},
	{"shareResults", "share_results", rbac.PermVulnsShare, rbac.ScopeGlobal, func(o vulnscan.Overrides) string { return scanBool(o.ShareResults) }},
	{"memoryBytes", "memory_bytes", rbac.PermVulnsSchedule, rbac.ScopeEnvironment, func(o vulnscan.Overrides) string { return scanInt(o.MemoryBytes) }},
	{"nanoCpus", "nano_cpus", rbac.PermVulnsSchedule, rbac.ScopeEnvironment, func(o vulnscan.Overrides) string { return scanInt(o.NanoCPUs) }},
	{"maxImageBytes", "max_image_bytes", rbac.PermVulnsSchedule, rbac.ScopeEnvironment, func(o vulnscan.Overrides) string { return scanInt(o.MaxImageBytes) }},
	{"budgetSeconds", "budget_seconds", rbac.PermVulnsSchedule, rbac.ScopeEnvironment, func(o vulnscan.Overrides) string { return scanInt(o.BudgetSeconds) }},
}

// thresholdEnvFields are the two threshold overrides, checked and audited after the scan fields (D-17, D-08). Both need
// vulns.policy on the environment, which is its own permission because a threshold decides what blocks a deploy.
var thresholdEnvFields = []scanEnvField{
	{"notifyMin", "notify_min", rbac.PermVulnsPolicy, rbac.ScopeEnvironment, func(o vulnscan.Overrides) string { return thresholdOverrideText(o.NotifyMin) }},
	{"blockMin", "block_min", rbac.PermVulnsPolicy, rbac.ScopeEnvironment, func(o vulnscan.Overrides) string { return thresholdOverrideText(o.BlockMin) }},
}

// gateEnvFields are the two gate switches, checked after the thresholds and audited with the scan fields (D-01). Both need
// vulns.policy on the environment: what blocks a deploy, and whether anyone may deploy past it, is a policy decision.
var gateEnvFields = []scanEnvField{
	{"blockEnabled", "block_enabled", rbac.PermVulnsPolicy, rbac.ScopeEnvironment, func(o vulnscan.Overrides) string { return scanBool(o.BlockEnabled) }},
	{"overrideAllowed", "override_allowed", rbac.PermVulnsPolicy, rbac.ScopeEnvironment, func(o vulnscan.Overrides) string { return scanBool(o.OverrideAllowed) }},
}

func thresholdOverrideText(tenths *int) string {
	return scanText(tenths, thresholdText)
}

// changedEnvFields is the fields of the table whose stored value differs between two sets of overrides.
func changedEnvFields(table []scanEnvField, old, now vulnscan.Overrides) []scanEnvField {
	var out []scanEnvField
	for _, f := range table {
		if f.value(old) != f.value(now) {
			out = append(out, f)
		}
	}
	return out
}

// changedScanEnvFields is the fields whose stored value differs between two sets of overrides.
func changedScanEnvFields(old, now vulnscan.Overrides) []scanEnvField {
	return changedEnvFields(scanEnvFields, old, now)
}

// changedVulnScanEnv is the audit details of a change of an environment's overrides: <field>_from and <field>_to for each
// field that changed, and shared_results_kept when sharing was turned off, because results already shared stay shared
// until each key's next scan (D-03).
func changedVulnScanEnv(fields []scanEnvField, old, now vulnscan.Overrides) map[string]string {
	out := map[string]string{}
	for _, f := range fields {
		out[f.key+"_from"], out[f.key+"_to"] = f.value(old), f.value(now)
	}
	if _, ok := out["share_results_to"]; ok && now.ShareResults != nil && !*now.ShareResults {
		out["shared_results_kept"] = "true"
	}
	return out
}

func vulnScanEnvForbidden(fields []string) error {
	return httpx.Problem(http.StatusForbidden, "forbidden", "You do not have permission to change "+strings.Join(fields, ", ")+" of this environment's scan policy.")
}

// VulnSchedulePreviewRequest is the body of POST /api/env/{envId}/vulns/scan/schedule-preview.
type VulnSchedulePreviewRequest struct {
	Schedule string `json:"schedule" maxLength:"100" doc:"A five-field cron expression, such as 30 3 * * *"`
}

// VulnSchedulePreviewInput is the request of the schedule preview.
type VulnSchedulePreviewInput struct {
	EnvironmentPathInput
	Body VulnSchedulePreviewRequest
}

// VulnSchedulePreviewBody is what a scan schedule would do.
type VulnSchedulePreviewBody struct {
	Valid    bool        `json:"valid" doc:"Whether vulnerability scanning accepts the expression"`
	Problem  string      `json:"problem" enum:",invalid,too_frequent" doc:"Why it is not accepted: invalid when it is not a five-field cron expression scanning can use, too_frequent when two of its next ten firings are less than the minimum interval (one hour) apart. Empty when valid"`
	NextRuns []time.Time `json:"nextRuns" doc:"The next three scans in the server's time zone, with this environment's start offset; empty when the expression is not valid"`
	Timezone string      `json:"timezone" doc:"The server's time zone the expression is read in"`
}

// VulnSchedulePreviewOutput wraps VulnSchedulePreviewBody for huma.
type VulnSchedulePreviewOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         VulnSchedulePreviewBody
}

// registerVulnSchedulePreview registers the scan schedule preview: it parses an expression and answers the next runs,
// and stores nothing and starts no scan.
func registerVulnSchedulePreview(r *httpx.Router, d VulnScanDeps) {
	httpx.Register(r, huma.Operation{
		OperationID: "previewVulnScanSchedule", Method: http.MethodPost, Path: "/api/env/{envId}/vulns/scan/schedule-preview",
		Summary: "Preview a vulnerability scan schedule",
		Description: "Checks a cron expression and answers the next three times it would scan this environment in the server's time zone, with this environment's start offset, " +
			"so the page shows what a schedule does before it is saved. An expression is valid when it is five fields and no two of its next ten firings are less than an hour apart. " +
			"An expression that is not valid answers 200 with valid false and the problem. It writes nothing and starts no scan. Needs environments.read on the environment.",
		Tags: []string{"environments"}, MaxBodyBytes: maxSchedulePreviewBody,
	}, rbac.Requirement{Perm: rbac.PermEnvironmentsRead, Scope: rbac.ScopeEnvironment},
		func(ctx context.Context, in *VulnSchedulePreviewInput) (*VulnSchedulePreviewOutput, error) {
			env := httpx.EnvFrom(ctx)
			if env == nil {
				return nil, huma.Error500InternalServerError("internal error")
			}
			now, loc := d.now(), d.location()
			body := VulnSchedulePreviewBody{NextRuns: []time.Time{}, Timezone: schedule.ZoneName(loc, now)}
			runs, err := schedule.NextRuns(in.Body.Schedule, env.ID, now, loc, schedulePreviewRuns, vulnscan.MinInterval)
			switch {
			case errors.Is(err, schedule.ErrTooFrequent):
				body.Problem = "too_frequent"
			case err != nil:
				body.Problem = "invalid"
			default:
				body.Valid = true
				for _, at := range runs {
					body.NextRuns = append(body.NextRuns, at.In(loc))
				}
			}
			return &VulnSchedulePreviewOutput{CacheControl: "no-store", Body: body}, nil
		})
}

// registerVulnScanEnvPolicy registers the environment policy routes.
func registerVulnScanEnvPolicy(r *httpx.Router, d VulnScanDeps) {
	httpx.Register(r, huma.Operation{
		OperationID: "getVulnScanEnvPolicy", Method: http.MethodGet, Path: "/api/env/{envId}/vulns/scan/policy",
		Summary: "Read an environment's scan policy",
		Description: "The overrides this environment sets itself (enabled, schedule with its preset, shareResults, the four limits, the notifyMin and blockMin thresholds and the two gate switches blockEnabled and overrideAllowed; null follows the instance default), " +
			"the policy that applies (effective, with notifyMinOrigin, blockMinOrigin, blockEnabledOrigin and overrideAllowedOrigin saying whether each is the instance default, global, or this environment's own, and blocking, which is true only while blockEnabled and scanning are both on) and the version a save must send back. An environment with no overrides answers every one null at version 0. Needs images.read (Viewer) on the environment.",
		Tags: []string{"environments"},
	}, rbac.Requirement{Perm: rbac.PermImagesRead, Scope: rbac.ScopeEnvironment},
		func(ctx context.Context, _ *EnvironmentPathInput) (*VulnScanEnvPolicyOutput, error) {
			env := httpx.EnvFrom(ctx)
			if env == nil || d.Policy == nil {
				return nil, vulnScanUnavailable()
			}
			body, err := readVulnScanEnvPolicy(ctx, d, env.ID)
			if err != nil {
				return nil, vulnScanFailure(d, "read the environment policy", err)
			}
			return &VulnScanEnvPolicyOutput{CacheControl: "no-store", Body: body}, nil
		})
	httpx.Register(r, huma.Operation{
		OperationID: "setVulnScanEnvPolicy", Method: http.MethodPut, Path: "/api/env/{envId}/vulns/scan/policy",
		Summary: "Change an environment's scan policy",
		Description: "Replaces the overrides this environment sets itself: every field is a value, or null (or left out) to follow the instance default again. " +
			"Each field that changes needs its own permission, and one missing permission refuses the whole request with 403 naming the field, storing nothing: enabled needs vulns.toggle on the environment (Env Admin), " +
			"schedule, schedulePreset and the four limits need vulns.schedule on the environment (Env Admin), notifyMin, blockMin, blockEnabled and overrideAllowed need vulns.policy on the environment (Env Admin), and shareResults needs vulns.share, which is the instance admin's. " +
			"A refusal names the fields in the order of this list, the scan fields first, then notifyMin and blockMin, then blockEnabled and overrideAllowed. " +
			"A threshold is a CVSS score from 0.1 to 10.0 with one decimal (422 policy_out_of_range); null or left out follows the instance default again. " +
			"A save that turns blockEnabled on is refused 422 blocking_needs_scanning when scanning would be off in this environment after the save, and 422 blocking_needs_agent for the local-socket environment, and stores nothing; turning scanning off while blockEnabled is on is allowed, blockEnabled is kept and effective.blocking reads false. " +
			"The schedule is a five-field cron expression that fires no more often than every hour (422 invalid_schedule, 422 schedule_too_frequent) and a limit is not negative (422). " +
			"version is the one read with the policy: a save made against any other version is 409 settings_changed. A save that changes nothing answers 200 and writes nothing. " +
			"A change tells the scan service: turning scanning off cancels the environment's queued scans, turning it on starts a first pass. " +
			"Turning shareResults off keeps the results already shared until each key's next scan. A change is audited as vuln.scan_policy_changed with the old and new value of every changed field other than the thresholds, and a change of a threshold as vuln.thresholds_changed; a save that changes both writes both. A change of blockEnabled or overrideAllowed is in the vuln.scan_policy_changed row as block_enabled and override_allowed with the old and new value.",
		Tags: []string{"environments"},
	}, rbac.Requirement{Perm: rbac.PermImagesRead, Scope: rbac.ScopeEnvironment}.
		NeverForTokens("changes the environment's scan policy; gated by images.read today (CP-2, G5)"),
		func(ctx context.Context, in *VulnScanEnvPolicyInput) (*VulnScanEnvPolicyOutput, error) {
			p, env := httpx.PrincipalFrom(ctx), httpx.EnvFrom(ctx)
			if p == nil {
				return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
			}
			if env == nil || d.Policy == nil || d.Store == nil || d.Audit == nil || d.Checker == nil {
				return nil, vulnScanUnavailable()
			}
			body, err := setVulnScanEnvPolicy(ctx, d, p, env.ID, in)
			if err != nil {
				return nil, err
			}
			return &VulnScanEnvPolicyOutput{CacheControl: "no-store", Body: body}, nil
		})
}

// readVulnScanEnvPolicy reads an environment's overrides, the defaults under them and the version.
func readVulnScanEnvPolicy(ctx context.Context, d VulnScanDeps, envID string) (VulnScanEnvPolicyBody, error) {
	def, _, err := d.Policy.Defaults(ctx)
	if err != nil {
		return VulnScanEnvPolicyBody{}, err
	}
	o, version, err := d.Policy.Env(ctx, envID)
	if err != nil {
		return VulnScanEnvPolicyBody{}, err
	}
	body := vulnScanEnvPolicyBody(envID, def, o, version)
	body.Timezone = d.zoneName()
	return body, nil
}

// setVulnScanEnvPolicy saves the overrides of an environment. The stored overrides are read in the transaction that
// writes, the fields that differ are diffed against them and each needs its permission before anything is written, then
// the new overrides are written and the audit row recorded. A save that changes nothing writes nothing.
func setVulnScanEnvPolicy(ctx context.Context, d VulnScanDeps, p *rbac.Principal, envID string, in *VulnScanEnvPolicyInput) (VulnScanEnvPolicyBody, error) {
	want, err := in.Body.overrides()
	if err != nil {
		return VulnScanEnvPolicyBody{}, err
	}
	tx, err := d.Store.Write.BeginTx(ctx, nil)
	if err != nil {
		return VulnScanEnvPolicyBody{}, vulnScanFailure(d, "begin", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed
	q := d.Store.Q.WithTx(tx)
	old, _, err := d.Policy.EnvOn(ctx, q, envID)
	if err != nil {
		return VulnScanEnvPolicyBody{}, vulnScanFailure(d, "read the environment policy", err)
	}
	// The scan fields come first, then the thresholds, in the order a refusal and the audit rows name them.
	// The gate switches follow the thresholds and are audited in the scan fields' row.
	fields, thresholds, gate := changedScanEnvFields(old, want), changedEnvFields(thresholdEnvFields, old, want), changedEnvFields(gateEnvFields, old, want)
	var refused []string
	for _, f := range append(append(append([]scanEnvField{}, fields...), thresholds...), gate...) {
		dec := d.Checker.Check(ctx, p, rbac.Requirement{Perm: f.perm, Scope: f.scope}, envID)
		if dec.Err != nil {
			return VulnScanEnvPolicyBody{}, vulnScanFailure(d, "check "+string(f.perm), dec.Err)
		}
		if !dec.Allowed {
			refused = append(refused, f.name)
		}
	}
	if len(refused) > 0 {
		return VulnScanEnvPolicyBody{}, vulnScanEnvForbidden(refused)
	}
	if err := refuseBlockingThatCannotRun(ctx, d, q, envID, old, want); err != nil {
		return VulnScanEnvPolicyBody{}, err
	}
	changed, err := d.Policy.SetEnv(ctx, q, envID, want, in.Body.Version, p.ID, d.now())
	switch {
	case errors.Is(err, vulnscan.ErrVersionChanged):
		who := ""
		if mayEditVulnScanEnvPolicy(ctx, d, p, envID) {
			who = lastVulnScanEnvAuthor(ctx, d, q, envID)
		}
		return VulnScanEnvPolicyBody{}, settingsChanged(who)
	case err != nil:
		if prob := vulnScanPolicyProblem(err); prob != nil {
			return VulnScanEnvPolicyBody{}, prob
		}
		return VulnScanEnvPolicyBody{}, vulnScanFailure(d, "save the environment policy", err)
	}
	if changed {
		// One row for the scan fields and one for the thresholds, each only when it has changes (D-18).
		for _, row := range []struct {
			action string
			fields []scanEnvField
		}{
			{audit.ActionVulnScanPolicyChanged, append(append([]scanEnvField{}, fields...), gate...)},
			{audit.ActionVulnThresholdsChanged, thresholds},
		} {
			if len(row.fields) == 0 {
				continue
			}
			if err := d.Audit.RecordTx(ctx, tx, audit.Entry{
				Actor: p.AuditActor(), Action: row.action, TargetType: auditTargetEnvironment, TargetID: envID, EnvID: envID,
				Result: audit.ResultSuccess, IP: httpx.ClientIP(ctx), UserAgent: in.UserAgent, Details: changedVulnScanEnv(row.fields, old, want),
			}); err != nil {
				return VulnScanEnvPolicyBody{}, vulnScanFailure(d, "audit", err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return VulnScanEnvPolicyBody{}, vulnScanFailure(d, "commit", err)
	}
	if changed {
		d.changed(ctx)
	}
	body, err := readVulnScanEnvPolicy(ctx, d, envID)
	if err != nil {
		return VulnScanEnvPolicyBody{}, vulnScanFailure(d, "read the environment policy", err)
	}
	return body, nil
}

// refuseBlockingThatCannotRun is the 422 of a save that turns blocking on for an environment where it could not run
// (D-02, D-03): scanning would be off after the save (blocking_needs_scanning), or the environment is the local-socket one
// (blocking_needs_agent). Only a save that turns blockEnabled to true is judged; one that keeps it on while scanning is
// turned off is allowed, the stored switch stays and the effective blocking reads false.
func refuseBlockingThatCannotRun(ctx context.Context, d VulnScanDeps, q *sqlc.Queries, envID string, old, want vulnscan.Overrides) error {
	if want.BlockEnabled == nil || !*want.BlockEnabled || (old.BlockEnabled != nil && *old.BlockEnabled) {
		return nil
	}
	def, _, err := d.Policy.DefaultsOn(ctx, q)
	if err != nil {
		return vulnScanFailure(d, "read the defaults", err)
	}
	if !vulnscan.Effective(def, want).Enabled {
		return httpx.Problem(http.StatusUnprocessableEntity, problemBlockingNeedsScanning, "Blocking needs scanning: turn scanning on for this environment first.")
	}
	if d.Envs == nil {
		return vulnScanUnavailable()
	}
	env, err := d.Envs.Get(ctx, envID)
	if err != nil {
		return vulnScanFailure(d, "read the environment", err)
	}
	if env.Kind == envs.KindLocal {
		return httpx.Problem(http.StatusUnprocessableEntity, problemBlockingNeedsAgent, "Blocking needs an agent: this environment reaches Docker through the server's own socket.")
	}
	return nil
}

// mayEditVulnScanEnvPolicy reports whether the caller holds a permission to change some field of the environment's
// scan policy (vulns.toggle, vulns.schedule or vulns.policy). The route is open to a Viewer, so that the 409 of a stale save does
// not tell the lowest role which colleague saved last; the policy's GET never shows who either.
func mayEditVulnScanEnvPolicy(ctx context.Context, d VulnScanDeps, p *rbac.Principal, envID string) bool {
	for _, perm := range []rbac.Perm{rbac.PermVulnsToggle, rbac.PermVulnsSchedule, rbac.PermVulnsPolicy} {
		if dec := d.Checker.Check(ctx, p, rbac.Requirement{Perm: perm, Scope: rbac.ScopeEnvironment}, envID); dec.Err == nil && dec.Allowed {
			return true
		}
	}
	return false
}

// lastVulnScanEnvAuthor is the display name of whoever saved the environment's overrides last, empty when nobody did or
// that person is gone.
func lastVulnScanEnvAuthor(ctx context.Context, d VulnScanDeps, q *sqlc.Queries, envID string) string {
	row, err := q.GetVulnScanEnvPolicy(ctx, envID)
	if err != nil || row.UpdatedBy == "" {
		return ""
	}
	return userDisplayName(ctx, d.Store, map[string]string{}, row.UpdatedBy)
}
