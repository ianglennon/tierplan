// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

// WakesWaiting is how many wakes wait for a pass.
func (c *Coordinator) WakesWaiting() int { return len(c.wake) }
