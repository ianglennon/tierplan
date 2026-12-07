// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import "time"

// The item codes the server itself gives a failed item, next to the codes the scan wire defines. They are never
// sent by an agent.
const (
	// CodeAgentGone: the agent's session ended while the item ran.
	CodeAgentGone = "agent_gone"
	// CodeBadReport: the agent's report was refused by ingest (D-16).
	CodeBadReport = "bad_report"
)

// Class says how a failure is retried (D-15).
type Class int

// The classes of a failure code.
const (
	// ClassTransient is retried at the next pass.
	ClassTransient Class = iota
	// ClassContent is retried after 24 hours, doubling up to 7 days: the image itself is the problem.
	ClassContent
	// ClassSchema is not retried until an agent reports the DB schema the scanner reads.
	ClassSchema
	// ClassBenign is no failure: nothing is stored and nothing is retried.
	ClassBenign
)

// ClassOf is a stub until the classes are implemented.
func ClassOf(code string) Class { return ClassTransient }

// NextAttempt is a stub until the classes are implemented.
func NextAttempt(code string, attempts int, at time.Time) time.Time { return at }

// DueInput is what Due decides from.
type DueInput struct {
	Code        string
	Attempts    int
	NextAttempt time.Time
	// ScannerVersion and Limits are what the failure was recorded under.
	ScannerVersion string
	Limits         string
	// CurrentScannerVersion and CurrentLimits are what an attempt now would run under.
	CurrentScannerVersion string
	CurrentLimits         string
	// AgentSchema is the DB schema an agent reports and WantSchema the one the scanner reads.
	AgentSchema   int
	WantSchema    int
	Now           time.Time
	IgnoreBackoff bool
}

// Due is a stub until the classes are implemented.
func Due(in DueInput) bool { return true }
