// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import type { TokenInfo } from "@/api/tokens";
import type { useT } from "@/i18n/use-t";

// environmentsText is the token's environments as one line of text: All, or the chosen names
// joined by ", ". A chosen set whose environments were all deleted says so. The rotate form and the
// show-once panel both print it, so the two cannot word it differently.
export function environmentsText(token: TokenInfo, t: ReturnType<typeof useT>): string {
  if (token.envScope !== "listed") return t("tokens.environmentsAll");
  const names = (token.envs ?? []).map((env) => env.name);
  return names.length === 0 ? t("tokens.envs.noneLeft") : names.join(", ");
}
