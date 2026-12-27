// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import type { ReadinessInfo, SelfUpdateInfo } from "@/api/selfupdate";

export function stageOf(_given: {
  readiness: ReadinessInfo | undefined;
  failed: boolean;
  held: boolean;
  state: SelfUpdateInfo | undefined;
  starting?: boolean;
  refused?: "running" | "closed";
}): string {
  return "";
}
