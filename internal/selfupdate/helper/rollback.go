// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"time"

	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// The way back.

const (
	lockLimit      = time.Minute
	oldLimit       = 3 * time.Minute
	reserveBytes   = 1 << 20
	rolledBackKept = 20
)

func (r *run) recordRolledBack(selfupdatewire.Reason) {}
