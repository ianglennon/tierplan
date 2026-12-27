// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"

	"github.com/ianglennon/tierplan/internal/selfupdate/driver"
)

// UpdateStarter is what starts a one-click update of TierPlan (driver.Driver).
type UpdateStarter interface {
	Start(ctx context.Context, req driver.Request) (driver.Started, error)
}
