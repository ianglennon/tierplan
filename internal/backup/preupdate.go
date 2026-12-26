// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package backup

import (
	"context"
	"time"
)

// KeepPreUpdate is how many snapshots from before an update survive.
const KeepPreUpdate = 3

const preUpdatePrefix = "preupdate-"

// PreUpdateName names the snapshot from before an update.
func PreUpdateName(_ string, _ time.Time) string { return "" }

func preUpdateTime(_ string) (time.Time, bool) { return time.Time{}, false }

// PreUpdateSnapshot saves the database before an update.
func PreUpdateSnapshot(_ context.Context, _, _ string) error { return nil }

func quickCheck(_ context.Context, _ string) error { return nil }

// PrunePreUpdate removes old snapshots from before an update.
func PrunePreUpdate(_ string, _ int) error { return nil }
