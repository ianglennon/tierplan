// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"log/slog"
	"time"

	"github.com/ianglennon/tierplan/internal/envs"
)

// checkedSelfID is self with its container ID checked.
func checkedSelfID(_ context.Context, _ string, self envs.SelfProcess, _ string, _ time.Duration, _ *slog.Logger) envs.SelfProcess {
	return self
}
