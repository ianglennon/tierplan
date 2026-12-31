// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery } from "@tanstack/react-query";

import { rolloutQuery } from "@/api/rollout";

export type Lost = "restarting" | "ownProxy" | "other";

export function useRolloutWatch() {
  const state = useQuery(rolloutQuery);
  return { state, lost: null as Lost | null, long: false };
}
