// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { api } from "@/api/client";
import { readProblem } from "@/api/problem";

// The query key of GET /api/warnings, shared by the header bell that reads it and
// the health stream that tells it to read again.
export const WARNINGS_KEY = ["warnings"] as const;

// The query key of GET /api/environments/warnings: the environment problems of
// the bell. The health stream invalidates it when an environment changes.
export const ENV_WARNINGS_KEY = ["environment-warnings"] as const;

// The query key of GET /api/me/warnings: the signed-in person's own API tokens that are about to
// expire (and, for an active instance admin, the service accounts' too). Creating, rotating or
// revoking a token reads it again, so an item goes as soon as the expiry moves out.
export const TOKEN_WARNINGS_KEY = ["token-warnings"] as const;

// What came of putting the notice of an update away. changed: the server has another outcome than
// the entry that was read, a newer update's or the same update's later one, so nothing was dismissed
// and the list is to be read again.
export type DismissAnswer = "dismissed" | "changed" | "failed";

// Takes the update_outcome warning of this update out of the bell, for every instance admin (D-63).
export async function dismissUpdateOutcome({
  updateId,
  outcome,
}: {
  updateId: string;
  outcome: string;
}): Promise<DismissAnswer> {
  try {
    const { error, response } = await api.POST("/api/settings/self-update/dismiss", {
      body: { updateId, outcome },
    });
    if (response.ok) return "dismissed";
    if (response.status === 409 && readProblem(error, response).type === "update_outcome_changed") {
      return "changed";
    }
    return "failed";
  } catch {
    return "failed";
  }
}
