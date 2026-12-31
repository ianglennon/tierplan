// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import "time"

// The time limits of the stages.
const (
	SettleAfterStart  time.Duration = 0
	NotWrittenFor     time.Duration = 0
	ProxySwarm        time.Duration = 0
	ProxyPerNode      time.Duration = 0
	ProxyStandalone   time.Duration = 0
	KeepalivedBefore  time.Duration = 0
	KeepalivedAfter   time.Duration = 0
	KeepalivedPerNode time.Duration = 0
	AgentStandalone   time.Duration = 0
	AgentSwarm        time.Duration = 0
	AgentPerNode      time.Duration = 0
)
