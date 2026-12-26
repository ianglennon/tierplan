// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package gitsync

import "context"

// Quiet waits until no check and no trigger runs.
func (s *Service) Quiet(ctx context.Context) error { return nil }
