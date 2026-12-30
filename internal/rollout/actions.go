// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"context"
	"errors"

	"github.com/ianglennon/tierplan/internal/audit"
)

// ErrMovedOn is the one answer to what comes too late: nothing was written.
var ErrMovedOn = errors.New("rollout: the run has moved on")

var errNotBuilt = errors.New("rollout: not built yet")

// By is who takes an action, and from where.
type By struct {
	Actor         audit.Actor
	IP, UserAgent string
}

// Retry is not built yet.
func (s *Store) Retry(context.Context, string, string, By) error { return errNotBuilt }

// Skip is not built yet.
func (s *Store) Skip(context.Context, string, string, By) error { return errNotBuilt }

// End is not built yet.
func (s *Store) End(context.Context, string, By) error { return errNotBuilt }

// Dismiss is not built yet.
func (s *Store) Dismiss(context.Context, string, audit.Entry) error { return errNotBuilt }
