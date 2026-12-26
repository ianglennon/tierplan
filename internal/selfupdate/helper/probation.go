// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"context"
	"time"

	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// Soak is how long the new server must run without a fault after it has said that it is ready (D-31).
const Soak = 30 * time.Second

// ReadyLimit is how long the new server may take to say that it is ready.
func ReadyLimit(databaseBytes int64) time.Duration { return 0 }

// Verdict is why the new server did not pass.
type Verdict struct {
	Reason   selfupdatewire.Reason
	ExitCode *int
	Cause    error
}

// Observe watches the new server.
func (r *run) Observe(ctx context.Context, id string) (*Verdict, error) { return nil, nil }
