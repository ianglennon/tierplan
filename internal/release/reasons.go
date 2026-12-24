// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

// Why a round failed (D-23). The list is closed: it is the list the last_error_code column of
// release_check_state checks against, and the UI has a sentence for each.
const (
	CodeRegistryUnreachable  = "registry_unreachable"
	CodeRegistryRefused      = "registry_refused"
	CodeRateLimited          = "rate_limited"
	CodeUnexpectedAnswer     = "unexpected_answer"
	CodeTrustRootUnavailable = "trust_root_unavailable"
	CodeTimedOut             = "timed_out"
)

var reasonCodes = []string{
	CodeRegistryUnreachable, CodeRegistryRefused, CodeRateLimited,
	CodeUnexpectedAnswer, CodeTrustRootUnavailable, CodeTimedOut,
}

// reasonOf says why a round that ended with err failed.
func reasonOf(err error) string {
	return CodeUnexpectedAnswer
}
