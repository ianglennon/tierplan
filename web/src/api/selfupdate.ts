// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { queryOptions } from "@tanstack/react-query";
import { useSyncExternalStore } from "react";

import { api } from "@/api/client";
import { isNoAnswer, isProblemBody, type ProblemField, readProblem } from "@/api/problem";
import type { components } from "@/api/schema";

// The key the reads of the server about its own update sit under: how it was installed, whether it
// is ready to update and where an update stands. Reading the key reads all of them.
export const SELF_UPDATE_KEY = ["settings", "self-update"] as const;

export type InstallInfo = components["schemas"]["SelfInstallBody"];
export type ReadinessInfo = components["schemas"]["ReadinessBody"];
export type SelfUpdateInfo = components["schemas"]["SelfUpdateBody"];
export type JobInfo = components["schemas"]["JobBody"];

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
// install is. A section that comes onto the page later shows the answer that is there, unless that
// is known to be old: the jobs indicator says so when the update of the proxies and agents moves on,
// also while nothing shows the answer.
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
  refetchOnMount: (query) => query.state.isInvalidated,
  refetchOnWindowFocus: false,
  refetchOnReconnect: false,
  gcTime: 0,
});

// The end of the log of the version that failed, of the update with that ID; null when none was
// kept. It is asked for when a person opens it and never on a timer, a window focus or a reconnect,
// and nothing is kept once the page is left.
export const updateLogQuery = (updateId: string) =>
  queryOptions({
    queryKey: [...SELF_UPDATE_KEY, "log", updateId],
    queryFn: async () => {
      const { data, response } = await api.GET("/api/settings/self-update/log");
      if (data) return data;
      if (response.status === 404) return null;
      throw new Error("GET /api/settings/self-update/log failed");
    },
    staleTime: Number.POSITIVE_INFINITY,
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
    // A proxy can word its 504 as a problem, so the status is asked first.
    if (isNoAnswer(response.status, isProblemBody(error)) || !isProblemBody(error)) {
      return { kind: "noAnswer" };
    }
    const { status, type, fields } = readProblem(error, response);
    const checks = error && "checks" in error ? error.checks : undefined;
    return { kind: "refused", status, type, fields, checks };
  } catch {
    // Not passed on: nothing of the request goes into an error that is kept or logged.
    return { kind: "noAnswer" };
  }
}

// What came of the request that downloads the image of the release on offer, or that cancels it.
export type DownloadRefused =
  // TierPlan refused it.
  | { kind: "refused"; status: number; type?: string }
  // Nothing says what the server did.
  | { kind: "noAnswer" };

function refusedOr(error: unknown, response: Response): DownloadRefused {
  if (isNoAnswer(response.status, isProblemBody(error)) || !isProblemBody(error)) {
    return { kind: "noAnswer" };
  }
  const { status, type } = readProblem(error, response);
  return { kind: "refused", status, type };
}

// Downloads the image of the release on offer. It takes nothing: the server downloads what it offers,
// and while one download runs it answers with that one (D-07).
export async function downloadSelfUpdate(): Promise<
  { kind: "started"; jobId: string } | DownloadRefused
> {
  try {
    const { data, error, response } = await api.POST("/api/settings/self-update/download");
    if (!data) return refusedOr(error, response);
    return typeof data.jobId === "string"
      ? { kind: "started", jobId: data.jobId }
      : { kind: "noAnswer" };
  } catch {
    return { kind: "noAnswer" };
  }
}

// Stops the download with that job, whoever started it, and answers with the job as it stands.
export async function cancelSelfUpdateDownload(
  jobId: string,
): Promise<{ kind: "cancelled"; job: JobInfo } | DownloadRefused> {
  try {
    const { data, error, response } = await api.POST(
      "/api/settings/self-update/download/{jobId}/cancel",
      { params: { path: { jobId } } },
    );
    return data ? { kind: "cancelled", job: data } : refusedOr(error, response);
  } catch {
    return { kind: "noAnswer" };
  }
}

// How often the job of a running download is read.
export const DOWNLOAD_POLL_MS = 1000;

export const downloadJobKey = (jobId: string) => ["jobs", jobId] as const;

// The job of a download, which counts its bytes. live says that the download is still running as far
// as the page knows: it is then asked for every second, also while no answer comes.
export const downloadJobQuery = (jobId: string, live: boolean) =>
  queryOptions({
    queryKey: downloadJobKey(jobId),
    queryFn: async () => {
      const { data } = await api.GET("/api/jobs/{jobId}", { params: { path: { jobId } } });
      if (!data) throw new Error("GET /api/jobs/{jobId} failed");
      return data;
    },
    refetchInterval: (query) => {
      const state = query.state.data?.state;
      const running = state ? state === "running" : live;
      return running ? DOWNLOAD_POLL_MS : false;
    },
    retry: false,
    gcTime: 0,
  });

// The update a person started on this page and that the page waits for. With no answer to the start
// it is not known that there is one. shape is how TierPlan was installed, as the readiness answer of
// the start said it, which the waiting screen words itself by.
export type WatchedUpdate = { version: string; shape?: ReadinessInfo["shape"] } & (
  | { updateId: string; giveUpAfterSeconds: number }
  // previous is the last update the page knew of when it sent the start, if any.
  | { unknown: true; previous?: string }
);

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

// The version of a start that got no answer and then showed no sign of having begun, for the dialog
// that says so. Null once it has.
let notStarted: string | null = null;

export function tellUpdateNotStarted(version: string | null): void {
  notStarted = version;
  for (const watcher of watchers) watcher();
}

export function useUpdateNotStarted(): string | null {
  return useSyncExternalStore(watch, () => notStarted);
}
