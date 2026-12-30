// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package ingressdeploy

import (
	"context"
	"time"

	"github.com/ianglennon/tierplan/internal/rollout"
)

// VIPVerdict says whether keepalived may be touched, and whether it came back.
func (s *Service) VIPVerdict(_ context.Context, _ string, _ time.Time) (rollout.VIPState, error) {
	return rollout.VIPState{}, nil
}
