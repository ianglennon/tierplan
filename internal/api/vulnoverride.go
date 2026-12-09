// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"strings"

	"github.com/ianglennon/tierplan/internal/stackops"
)

// VulnOverrideBody is a person's reasoned override of the vulnerability gate for one deploy (D-14). It is request scoped:
// it reaches the gate with the request and is kept nowhere, not with the job, the revision or the draft.
type VulnOverrideBody struct {
	// Reason carries no length tags on purpose: the bounds are of the trimmed text, which a schema cannot say, and a
	// reason that breaks them is the 422 vuln_override_reason the dialog words, not a generic validation failure.
	Reason string   `json:"reason" doc:"Why the person accepts the risk, 1 to 500 characters once trimmed (422 vuln_override_reason otherwise). Stored in the audit log with their name"`
	Keys   []string `json:"keys" minItems:"1" maxItems:"200" doc:"The content keys the review or the refusal showed as blocked or unverified, each a digest and a platform as \"sha256:<64 hex> os/arch[/variant]\" (or the token form the refusal's keys use). An override covers only these: every blocked or unverified image must be named, and a key that does not parse is 422 vuln_override_keys"`
}

// gate is the override as the gate takes it: the reason trimmed, the keys as sent. The gate parses them again and decides
// for itself at the lock (D-15), so nothing here is trusted by it.
func (b *VulnOverrideBody) gate() *stackops.GateOverride {
	if b == nil {
		return nil
	}
	return &stackops.GateOverride{Reason: strings.TrimSpace(b.Reason), Keys: append([]string(nil), b.Keys...)}
}
