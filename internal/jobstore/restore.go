// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// This file is what the record holds of a restore of a backup. The restore replaces the database its own job is written in,
// so the job is started by one process and its end is written by the next (D-30).

package jobstore

// RestoreItemID is the ID of the one item of the job of a restore, used by the route that starts it and by the writes of
// how it ended.
const RestoreItemID = "restore"
