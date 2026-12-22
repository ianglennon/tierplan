// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package agents

import (
	"context"

	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/proto/wire"
)

// CheckHelloNode is checkHelloNode for the tests of package agents_test, which race two
// checks on one row without a transport in the way.
func (s *Service) CheckHelloNode(ctx context.Context, envID string, row sqlc.Agent, f wire.Facts) error {
	return s.checkHelloNode(ctx, envID, row, f)
}

// Strikes is how many agents have a pending strike.
func (s *Service) Strikes() int {
	s.strikeMu.Lock()
	defer s.strikeMu.Unlock()
	return len(s.strikes)
}
