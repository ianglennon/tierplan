// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { queryOptions } from "@tanstack/react-query";
import { useSyncExternalStore } from "react";

import { api } from "@/api/client";
import { isProblemBody, type ProblemField, readProblem } from "@/api/problem";
import type { components } from "@/api/schema";

// The key the reads of the server about its own update sit under: how it was installed, whether it
// is ready to update and where an update stands. Reading the key reads all of them.
export const SELF_UPDATE_KEY = ["settings", "self-update"] as const;

export type InstallInfo = components["schemas"]["SelfInstallBody"];
export type ReadinessInfo = components["schemas"]["ReadinessBody"];
export type SelfUpdateInfo = components["schemas"]["SelfUpdateBody"];

// How this TierPlan was installed. The server reads it from its own container at each request. It is
// asked for when About is opened and when a person asks again: never on a timer, a window focus or a
// reconnect (D-25). Nothing is kept once the page is left, so an old answer is never shown again.
export const installQuery = queryOptions({
  queryKey: [...SELF_UPDATE_KEY, "install"],
  queryFn: async () => {
    const { data } = await api.GET("/api/settings/install");
    if (!data) throw new Error("GET /api/settings/install failed");
    return data;
  },
  refetchOnWindowFocus: false,
  refetchOnReconnect: false,
  gcTime: 0,
});

// A read that TierPlan refused because it is being updated (503 updating). That is the paused state,
// which the banner tells, and not a read that failed.
export class HeldByUpdate extends Error {
  constructor() {
    super("TierPlan is being updated");
    this.name = "HeldByUpdate";
  }
}

// Whether an update of this TierPlan could start at this moment. The server makes the checks at each
// request. It is read as the install is: when About is opened, when a person asks again and when the
// release on offer changes on the page (D-25, D-49).
export const readinessQuery = queryOptions({
  queryKey: [...SELF_UPDATE_KEY, "readiness"],
  queryFn: async () => {
    const { data, error, response } = await api.GET("/api/settings/update-readiness");
    if (data) return data;
    if (response.status === 503 && readProblem(error, response).type === "updating") {
      throw new HeldByUpdate();
    }
    throw new Error("GET /api/settings/update-readiness failed");
  },
  refetchOnWindowFocus: false,
  refetchOnReconnect: false,
  gcTime: 0,
});

// How often the state is read while an update or a download runs.
export const UPDATE_POLL_MS = 5000;

// Where an update of this TierPlan stands: whether there is a button, what runs now and how the last
// one ended. Every section that shows any of it reads this one query. The server asks its engine at
// each read, so it is read on a timer only while an update or a download runs, and otherwise as the
// install is. A section that comes onto the page later shows the answer that is there.
export const selfUpdateQuery = queryOptions({
  queryKey: [...SELF_UPDATE_KEY, "state"],
  queryFn: async () => {
    const { data } = await api.GET("/api/settings/self-update");
    if (!data) throw new Error("GET /api/settings/self-update failed");
    return data;
  },
  refetchInterval: (query) => {
    const state = query.state.data;
    return state?.inProgress || state?.download?.state === "running" ? UPDATE_POLL_MS : false;
  },
  refetchOnMount: false,
  refetchOnWindowFocus: false,
  refetchOnReconnect: false,
  gcTime: 0,
});

// What came of the request that starts an update.
export type StartAnswer =
  | { kind: "started"; updateId: string; giveUpAfterSeconds: number }
  // TierPlan refused it, so nothing was started.
  | {
      kind: "refused";
      status: number;
      type?: string;
      fields: ProblemField[];
      // The readiness checks of not_ready.
      checks?: ReadinessInfo["checks"];
    }
  // Nothing says what the server did: the connection dropped, or something in between answered.
  | { kind: "noAnswer" };

// The one request that makes TierPlan replace itself (D-01, D-03): the person's password and the
// confirmation value of the release they were shown, and nothing else. Only TierPlan's own answer
// says that nothing was started, so anything else is no answer.
export async function startSelfUpdate(body: {
  currentPassword: string;
  confirmation: string;
}): Promise<StartAnswer> {
  try {
    const { data, error, response } = await api.POST("/api/settings/self-update/start", { body });
    if (data) {
      const { updateId, giveUpAfterSeconds } = data;
      if (typeof updateId !== "string") return { kind: "noAnswer" };
      return { kind: "started", updateId, giveUpAfterSeconds };
    }
    if (!isProblemBody(error)) return { kind: "noAnswer" };
    const { status, type, fields } = readProblem(error, response);
    const checks = error && "checks" in error ? error.checks : undefined;
    return { kind: "refused", status, type, fields, checks };
  } catch {
    // Not passed on: nothing of the request goes into an error that is kept or logged.
    return { kind: "noAnswer" };
  }
}

// The update a person started on this page and that the page waits for. With no answer to the start
// it is not known that there is one.
export type WatchedUpdate =
  | { updateId: string; version: string; giveUpAfterSeconds: number }
  | { unknown: true; version: string };

let watched: WatchedUpdate | null = null;
const watchers = new Set<() => void>();

// null ends the watching.
export function watchUpdate(next: WatchedUpdate | null): void {
  watched = next;
  for (const watcher of watchers) watcher();
}

function watch(watcher: () => void): () => void {
  watchers.add(watcher);
  return () => {
    watchers.delete(watcher);
  };
}

export function useWatchedUpdate(): WatchedUpdate | null {
  return useSyncExternalStore(watch, () => watched);
}
