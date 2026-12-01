// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package agents

import (
	"slices"
	"strings"
	"time"

	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/proto/wire"
)

// hostnameMismatchRetryAfter is how long an agent that does not know hostname_mismatch is
// told to wait, with the rate_limited code it already retries (hostnameMismatchRefusal).
const hostnameMismatchRetryAfter = 15 * time.Second

// hostnameMismatchSince is the first agent release that knows hostname_mismatch and backs off
// on it. An agent before it does not, and would exit at its first enrolment on that code. A
// version that is not a release (a dev build) cannot be compared and is treated as older
// (D-07a).
var hostnameMismatchSince = [3]int{0, 3, 0}

const (
	// auditHostnameInvalid is the audit reason of an enrolment whose host name is not a valid
	// DNS host name (D-06).
	auditHostnameInvalid = "hostname_invalid"
	// auditHostnameNotNode is the audit reason of a swarm enrolment whose host name is not the
	// one the swarm lists for the node (D-06, set by the swarm check).
	auditHostnameNotNode = "hostname_not_node"
)

const (
	maxHostLabel = 63
	maxHostName  = 253
)

// validHostname reports whether name is a DNS host name of RFC 1123 labels: ASCII letters,
// digits and hyphen, each label 1 to 63 bytes and neither starting nor ending with a hyphen,
// the whole at most 253 bytes without one optional trailing dot. It counts bytes, so any
// non-ASCII character, underscore or space makes it false, as does an empty name.
func validHostname(name string) bool {
	name = strings.TrimSuffix(name, ".")
	if name == "" || len(name) > maxHostName {
		return false
	}
	for label := range strings.SplitSeq(name, ".") {
		if len(label) < 1 || len(label) > maxHostLabel {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := range len(label) {
			c := label[i]
			isAlnum := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
			if !isAlnum && c != '-' {
				return false
			}
		}
	}
	return true
}

// hostnameMismatchRefusal is the refusal of an enrolment whose host name is refused. An agent
// from hostnameMismatchSince on gets hostname_mismatch, which it backs off on and keeps
// running. An older agent, or one whose version is not a release, would take that unknown
// code for a refusal that does not pass and exit at its first enrolment, so it gets
// rate_limited, which every agent retries without exiting, with the time to wait. The audit
// reason is auditReason for both. The detail never echoes the name the agent reported.
func hostnameMismatchRefusal(agentVersion, auditReason string) *tunnel.RefuseError {
	re := &tunnel.RefuseError{
		Code: wire.RefuseHostnameMismatch, AuditReason: auditReason,
		Detail: "the host name this host reports must be a valid DNS name of letters, digits and hyphens (RFC 1123), " +
			"and on a swarm it must be the name the swarm lists for this node; rename the host and restart the agent",
	}
	if v, ok := tunnel.ParseVersion(agentVersion); !ok || slices.Compare(v[:], hostnameMismatchSince[:]) < 0 {
		re.Code, re.RetryAfter = wire.RefuseRateLimited, hostnameMismatchRetryAfter
	}
	return re
}
