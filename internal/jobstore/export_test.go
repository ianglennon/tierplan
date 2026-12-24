// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package jobstore

import "time"

// SetTicks gives the test the hourly run's ticks, so it needs no clock and no sleep.
func (s *Store) SetTicks(ticks <-chan time.Time) { s.ticks = ticks }
