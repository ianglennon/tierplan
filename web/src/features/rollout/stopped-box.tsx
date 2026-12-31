// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import type { RolloutRow, RolloutRun } from "@/api/rollout";

export function StoppedBox(_: { run: RolloutRun; rows: RolloutRow[]; lost: boolean }) {
  return null;
}
