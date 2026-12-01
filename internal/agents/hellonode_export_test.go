// SPDX-License-Identifier: AGPL-3.0-or-later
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
