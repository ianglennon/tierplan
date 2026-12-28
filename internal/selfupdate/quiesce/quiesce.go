// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package quiesce is the note by which a server says that it has stopped serving on purpose.
package quiesce

import (
	"context"
	"log/slog"
	"time"
)

// Clock dates the note and counts the time between two writes.
type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

// Keep writes nothing yet.
func Keep(context.Context, string, string, Clock, *slog.Logger) (end func()) { return func() {} }

// Fresh finds nothing yet.
func Fresh(string, string, time.Time) bool { return false }
