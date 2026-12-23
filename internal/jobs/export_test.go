// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package jobs

// AwaitEnds returns once the writer has emptied its queue, as Close waits for it, on a hub that goes on running.
func (h *Hub) AwaitEnds() { h.drainEnds() }
