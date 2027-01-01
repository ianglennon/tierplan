// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { type QueryClient, queryOptions } from "@tanstack/react-query";

import { api } from "@/api/client";
import { isNoAnswer, isProblemBody, type ProblemField, readProblem } from "@/api/problem";
import type { components } from "@/api/schema";
import { HeldByUpdate, SELF_UPDATE_KEY } from "@/api/selfupdate";
import { WARNINGS_KEY } from "@/api/warnings";

// How an update of TierPlan and of what it runs stands, what one would cover, and the decisions about one that stopped
// (FLEET-02, FLEET-03). Every request about it is here.

export type Rollout = components["schemas"]["SelfUpdateRolloutBody"];
export type RolloutRun = components["schemas"]["SelfUpdateRolloutRunBody"];
export type RolloutRow = components["schemas"]["SelfUpdateRolloutRowBody"];
export type RolloutPlan = components["schemas"]["SelfUpdatePlanBody"];

// TierPlan itself refused the read, for the session or the permission. Everything else that fails it is no answer, or
// as good as none to a page that already shows the update.
export class RolloutRefused extends Error {
  constructor() {
    super("TierPlan refused the read of the update");
    this.name = "RolloutRefused";
  }
}

// One read gives up after this, so that a connection that a restart left hanging is told as no answer.
export const ROLLOUT_LIMIT_MS = 3000;

function isRollout(data: unknown): data is Rollout {
  return (
    typeof data === "object" &&
    data !== null &&
    "run" in data &&
    "rows" in data &&
    Array.isArray(data.rows)
  );
}

// The latest update and its rows. It is read from the database alone, so it is answered while TierPlan holds every
// change. The timer is the watch of the progress page; here it is read once, and again on every window focus. A read
// is made and fails also where the browser takes itself to be offline, so that the page can say that it has no answer.
export const rolloutQuery = queryOptions({
  queryKey: [...SELF_UPDATE_KEY, "rollout"],
  queryFn: async ({ signal }): Promise<Rollout> => {
    const abort = new AbortController();
    const limit = setTimeout(() => abort.abort(), ROLLOUT_LIMIT_MS);
    signal.addEventListener("abort", () => abort.abort());
    try {
      const { data, error, response } = await api.GET("/api/settings/self-update/rollout", {
        signal: abort.signal,
      });
      if (isRollout(data)) return data;
      if ((response.status === 401 || response.status === 403) && isProblemBody(error)) {
        throw new RolloutRefused();
      }
      throw new Error("GET /api/settings/self-update/rollout failed");
    } finally {
      clearTimeout(limit);
    }
  },
  retry: false,
  networkMode: "always",
  refetchOnWindowFocus: "always",
  gcTime: 0,
});

// refreshRollout reads the latest update again, and the bell, which tells of it too and otherwise asks once a minute. A
// decision about an update changes both.
export function refreshRollout(client: QueryClient): void {
  void client.invalidateQueries({ queryKey: rolloutQuery.queryKey, exact: true });
  void client.invalidateQueries({ queryKey: WARNINGS_KEY });
}

// What an update to the release on offer would cover beside the server. The server asks the hosts at each request, so it
// is read when a person opens what shows it or asks again, never on a timer or a window focus. It can take half a minute,
// so a read that failed is not made again unasked: that would double the wait for Check again. The key is not under
// that of the progress, so that reading the progress again asks no host.
export const rolloutPlanQuery = queryOptions({
  queryKey: [...SELF_UPDATE_KEY, "rollout-plan"],
  queryFn: async () => {
    const { data, error, response } = await api.GET("/api/settings/self-update/rollout/plan");
    if (data) return data;
    if (response.status === 503 && readProblem(error, response).type === "updating") {
      throw new HeldByUpdate();
    }
    throw new Error("GET /api/settings/self-update/rollout/plan failed");
  },
  retry: false,
  refetchOnWindowFocus: false,
  refetchOnReconnect: false,
  gcTime: 0,
});

// What came of a decision about an update.
export type RolloutAnswer =
  | { kind: "done" }
  // TierPlan refused it, so nothing was changed.
  | { kind: "refused"; status: number; type?: string; fields: ProblemField[] }
  // Nothing says what the server did.
  | { kind: "noAnswer" };

async function decision(
  send: () => Promise<{ error?: unknown; response: Response }>,
): Promise<RolloutAnswer> {
  try {
    const { error, response } = await send();
    if (response.ok) return { kind: "done" };
    if (isNoAnswer(response.status, isProblemBody(error)) || !isProblemBody(error)) {
      return { kind: "noAnswer" };
    }
    const { status, type, fields } = readProblem(error, response);
    return { kind: "refused", status, type, fields };
  } catch {
    // Not passed on: nothing of the request, and so no password, goes into an error that is kept or logged.
    return { kind: "noAnswer" };
  }
}

// Queues the failed part that rowId is of for a new attempt.
export function retryRollout(body: components["schemas"]["RolloutPartBody"]) {
  return decision(() => api.POST("/api/settings/self-update/rollout/retry", { body }));
}

// Leaves that part out of this update and lets it go on.
export function skipRollout(body: components["schemas"]["RolloutPartBody"]) {
  return decision(() => api.POST("/api/settings/self-update/rollout/skip", { body }));
}

// Ends a stopped update for good.
export function endRollout(body: components["schemas"]["RolloutEndBody"]) {
  return decision(() => api.POST("/api/settings/self-update/rollout/end", { body }));
}

// Takes the bell's entry about a finished or ended update away, for every instance admin.
export function dismissRollout(body: components["schemas"]["RolloutDismissBody"]) {
  return decision(() => api.POST("/api/settings/self-update/rollout/dismiss", { body }));
}
