// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import "context"

// SelfCheck is what a check of the own container ID says.
type SelfCheck string

// The answers of ConfirmSelf.
const (
	// SelfConfirmed is that the container of the ID holds the data directory as this process does.
	SelfConfirmed SelfCheck = "confirmed"
	// SelfMismatch is that the engine knows the ID as another container.
	SelfMismatch SelfCheck = "mismatch"
	// SelfUnknown is that the question could not be answered.
	SelfUnknown SelfCheck = "unknown"
)

// ConfirmSelf says whether the container of SelfID is this process's container.
func (s *Service) ConfirmSelf(context.Context) SelfCheck { return SelfUnknown }
