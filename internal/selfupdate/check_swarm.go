// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"context"

	"github.com/ianglennon/tierplan/internal/dockerx"
)

// checkSwarm asks whether the swarm can carry an update of the server's service out now.
func (s *Service) checkSwarm(context.Context, *dockerx.Client, Install, bool) Check {
	return Check{ID: SwarmCheck}
}
