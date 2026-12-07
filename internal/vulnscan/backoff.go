// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

// The item codes the server itself gives a failed item, next to the codes the scan wire defines. They are never
// sent by an agent.
const (
	// CodeAgentGone: the agent's session ended while the item ran.
	CodeAgentGone = "agent_gone"
	// CodeBadReport: the agent's report was refused by ingest (D-16).
	CodeBadReport = "bad_report"
)
