// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

// Outcome is what a round came to.
type Outcome struct {
	// Cancelled says that the check was off before the round ended: nothing was recorded.
	Cancelled bool
	// Offer is the version the round offers, with its v; empty when it offers none.
	Offer string
	// Code says why the round failed; empty when it did not.
	Code string
	// Err is what failed or cancelled the round, for the log. No route carries its text.
	Err error
}
