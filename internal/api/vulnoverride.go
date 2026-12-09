// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/vulnscan"
)

// The problem types of an override the route refuses before anything starts (D-15). The console words each one in the
// override dialog, so each has a code of its own.
const (
	problemVulnOverrideForbidden  = "vuln_override_forbidden"
	problemVulnOverrideNotAllowed = "vuln_override_not_allowed"
	problemVulnOverrideReason     = "vuln_override_reason"
	problemVulnOverrideKeys       = "vuln_override_keys"

	// maxVulnOverrideReason and maxVulnOverrideKeys bound the reason (in characters, once trimmed) and the key list.
	maxVulnOverrideReason = 500
	maxVulnOverrideKeys   = 200
)

// VulnOverrideBody is a person's reasoned override of the vulnerability gate for one deploy (D-14). It is request scoped:
// it reaches the gate with the request and is kept nowhere, not with the job, the revision or the draft.
type VulnOverrideBody struct {
	// Reason carries no length tags on purpose: the bounds are of the trimmed text, which a schema cannot say, and a
	// reason that breaks them is the 422 vuln_override_reason the dialog words, not a generic validation failure.
	Reason string `json:"reason" doc:"Why the person accepts the risk, 1 to 500 characters once trimmed (422 vuln_override_reason otherwise). Stored in the audit log with their name"`
	// Keys carries no count tags and is not required, for the same reason: an empty, missing or over-long list is the
	// 422 vuln_override_keys the dialog words, never a generic validation failure.
	Keys []string `json:"keys,omitempty" required:"false" doc:"The content keys the review or the refusal showed as blocked or unverified, 1 to 200, each a digest and a platform as \"sha256:<64 hex> os/arch[/variant]\" (or the token form the refusal's keys use). An override covers only these: every blocked or unverified image must be named. A list that is empty, missing, longer than 200 or holds a key that does not parse is 422 vuln_override_keys"`
}

// gate is the override as the gate takes it: the reason trimmed, the keys as sent. The gate parses them again and decides
// for itself at the lock (D-15), so nothing here is trusted by it.
func (b *VulnOverrideBody) gate() *stackops.GateOverride {
	if b == nil {
		return nil
	}
	return &stackops.GateOverride{Reason: strings.TrimSpace(b.Reason), Keys: append([]string(nil), b.Keys...)}
}

// checkVulnOverride is the first of the two checks of an override (D-15): it runs before the job starts, so a person who
// could never be honoured is told at once and nothing is stored or started. The gate checks again when the deploy holds the
// lock, because the permission and the environment's setting can change while a job waits. A nil body passes. The refusals
// are, in this order, 403 vuln_override_forbidden for a caller without vulns.override on the environment, 409
// vuln_override_not_allowed where the environment's effective override_allowed is off (no gate counts as off), 422
// vuln_override_reason for a reason that is blank or longer than 500 characters once trimmed, and 422 vuln_override_keys
// for no key, more than 200, or one that does not parse. The reason is never put in an error or a log line: it reaches
// the audit log only through the gate's vuln.override_used row.
func checkVulnOverride(ctx context.Context, checker *rbac.Checker, scan stackops.ScanGate, p *rbac.Principal, envID string, body *VulnOverrideBody) error {
	if body == nil {
		return nil
	}
	if checker == nil || p == nil {
		return httpx.Problem(http.StatusForbidden, problemVulnOverrideForbidden, "You don't have permission to override vulnerability blocks in this environment.")
	}
	dec := checker.Check(ctx, p, rbac.Require(rbac.PermVulnsOverride), envID)
	if dec.Err != nil {
		return huma.Error500InternalServerError("internal error")
	}
	if !dec.Allowed {
		return httpx.Problem(http.StatusForbidden, problemVulnOverrideForbidden, "You don't have permission to override vulnerability blocks in this environment.")
	}
	if scan == nil || !scan.Policy(ctx, envID).OverrideAllowed {
		return httpx.Problem(http.StatusConflict, problemVulnOverrideNotAllowed, "Overrides are turned off in this environment.")
	}
	if reason := strings.TrimSpace(body.Reason); reason == "" || utf8.RuneCountInString(reason) > maxVulnOverrideReason {
		return httpx.Problem(http.StatusUnprocessableEntity, problemVulnOverrideReason, "Give a reason of 1 to 500 characters for the override.")
	}
	if len(body.Keys) == 0 || len(body.Keys) > maxVulnOverrideKeys {
		return httpx.Problem(http.StatusUnprocessableEntity, problemVulnOverrideKeys, "Name each blocked or unverified image to override it, at most 200.")
	}
	for _, text := range body.Keys {
		if _, err := parseVulnOverrideKey(text); err != nil {
			return httpx.Problem(http.StatusUnprocessableEntity, problemVulnOverrideKeys, "One of the images the override names is not valid. Name each blocked or unverified image as the refusal showed it.")
		}
	}
	return nil
}

// parseVulnOverrideKey reads a key as the gate does: "digest platform" as a refusal gives it, or the token form.
func parseVulnOverrideKey(text string) (vulnscan.Key, error) {
	if digest, platform, ok := strings.Cut(text, " "); ok {
		return vulnscan.ParseKey(digest, platform)
	}
	return vulnscan.ParseToken(text)
}
