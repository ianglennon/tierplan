// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package exchange

import "errors"

// ErrUnfinished is the refusal of work on a data directory that holds an update which has not ended.
var ErrUnfinished = errors.New("TierPlan is being updated, or an update was interrupted. Start TierPlan once and let it finish, then run this again")

// RefuseUnfinished is not written yet.
func RefuseUnfinished(string) error { return nil }
