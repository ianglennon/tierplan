// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"time"

	"github.com/ianglennon/tierplan/proto/scanwire"
)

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

// The bounds of the content-bound backoff (D-15): the first retry waits a day and each failure doubles the wait
// up to a week.
const (
	contentBackoffBase = 24 * time.Hour
	contentBackoffMax  = 7 * 24 * time.Hour
)

// ClassOf returns the class of a failure code (D-15).
//
//   - transient: agent_gone (the code the server gives), busy, stopped, no_space, db_missing and scanner_error;
//   - content-bound: too_large, resource_limit, timeout and result_too_large, and bad_report: a refusal is a
//     function of the content and the holder, so repeating it at every pass would export the image again and
//     write another security audit row each time;
//   - schema-bound: db_schema;
//   - benign: image_gone.
//
// Every other code is transient: the unknown ones, "", and the wire codes that describe the agent or its host and
// not the image (scanner_digest_mismatch, scanner_unavailable, disabled_by_host, host_too_small, sandbox_mismatch,
// invalid_request and insecure_session). The planner keeps an item away from an agent that reports one of those,
// so they rarely reach a stored failure, and when one does the next pass may find another holder.
func ClassOf(code string) Class {
	switch code {
	case scanwire.ErrTooLarge, scanwire.ErrResourceLimit, scanwire.ErrTimeout, scanwire.ErrResultTooLarge, CodeBadReport:
		return ClassContent
	case scanwire.ErrDBSchema:
		return ClassSchema
	case scanwire.ErrImageGone:
		return ClassBenign
	}
	return ClassTransient
}

// NextAttempt returns the earliest time the next attempt on the content is allowed, after the attempts-th failure
// with code at time at: at itself for a transient failure (the next pass is due), 24 hours doubled for each
// failure before this one up to 7 days for a content-bound one, and the zero time for a schema-bound failure,
// which waits for a schema and not for a time, and for a benign outcome, which waits for nothing.
func NextAttempt(code string, attempts int, at time.Time) time.Time {
	switch ClassOf(code) {
	case ClassContent:
		wait := contentBackoffBase
		for n := 1; n < attempts && wait < contentBackoffMax; n++ {
			wait *= 2
		}
		return at.Add(min(wait, contentBackoffMax))
	case ClassSchema, ClassBenign:
		return time.Time{}
	}
	return at
}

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

// Due reports whether an attempt on content that failed is allowed now (D-15, D-20). An on-demand caller sets
// IgnoreBackoff and is always due. A failure recorded under another scanner version, or another limits string,
// than the ones an attempt would run under is due at once: the reason it failed may be gone. A scanner version
// that is not known now (empty) resets nothing. Otherwise a transient failure and a benign outcome are due at the
// next pass, a content-bound failure when its next attempt has come, and a schema-bound failure when an agent
// reports the schema the scanner reads.
func Due(in DueInput) bool {
	if in.IgnoreBackoff || in.Code == "" {
		return true
	}
	if in.CurrentScannerVersion != "" && in.ScannerVersion != in.CurrentScannerVersion || in.Limits != in.CurrentLimits {
		return true
	}
	switch ClassOf(in.Code) {
	case ClassContent:
		return !in.Now.Before(in.NextAttempt)
	case ClassSchema:
		return in.WantSchema != 0 && in.AgentSchema == in.WantSchema
	}
	return true
}
