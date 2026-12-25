// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { type QueryClient, queryOptions } from "@tanstack/react-query";

import { api } from "@/api/client";
import { readProblem } from "@/api/problem";
import type { components } from "@/api/schema";
import { WARNINGS_KEY } from "@/api/warnings";

export type ReleaseState = components["schemas"]["ReleaseStateBody"];
export type ReleaseNotesList = components["schemas"]["ReleaseNotesListBody"];
export type ReleaseNote = components["schemas"]["ReleaseNotesBody"];

// How often the state is read while a check is running.
export const CHECK_POLL_MS = 2000;
// How often it is read the rest of the time: as often as the bell reads its list, so that the two do
// not contradict each other for long after a check the server started by itself.
export const IDLE_POLL_MS = 60_000;

// The query key of GET /api/settings/releases/notes. It is not under the state's own key, so that a
// read of the state does not take the notes with it.
export const RELEASE_NOTES_KEY = ["settings", "release-notes"] as const;

// The ["settings", "releases"] query: what the server knows of newer TierPlan releases. Reading it
// starts no check. It is read again while something on the page is showing it: often while its answer
// says a check is running, slowly otherwise, and never on a build that does not check, which has
// nothing new to tell.
export const releasesQuery = queryOptions({
  queryKey: ["settings", "releases"],
  queryFn: async () => {
    const { data } = await api.GET("/api/settings/releases");
    if (!data) throw new Error("GET /api/settings/releases failed");
    return data;
  },
  refetchInterval: (query) => {
    const state = query.state.data;
    if (state?.checking) return CHECK_POLL_MS;
    return state?.unavailableReason === "" ? IDLE_POLL_MS : false;
  },
});

// The notes of the releases up to the offered one, as the server stored them. The offer is part of
// the key and is not sent: it keeps the notes of one offer from being shown under another. Only a
// page that has an offer to show asks for them.
export const releaseNotesQuery = (offer: string) =>
  queryOptions({
    queryKey: [...RELEASE_NOTES_KEY, offer],
    queryFn: async () => {
      const { data } = await api.GET("/api/settings/releases/notes");
      if (!data) throw new Error("GET /api/settings/releases/notes failed");
      return data;
    },
  });

// refreshReleaseNews reads again what tells of a release elsewhere: the bell and the notes. A check
// that ended, a skip, an undo and a saved switch each change it.
export async function refreshReleaseNews(client: QueryClient): Promise<void> {
  await Promise.all([
    client.invalidateQueries({ queryKey: WARNINGS_KEY }),
    client.invalidateQueries({ queryKey: RELEASE_NOTES_KEY }),
  ]);
}

// showReleaseState puts the state a write answered with on the page. A read sent before the write
// must not overwrite it.
export async function showReleaseState(client: QueryClient, state: ReleaseState): Promise<void> {
  await client.cancelQueries({ queryKey: releasesQuery.queryKey, exact: true });
  client.setQueryData(releasesQuery.queryKey, state);
  void refreshReleaseNews(client);
}

// readReleasesAgain reads the state again after a write that did not go through, and what tells of a
// release elsewhere with it: the state may be why, and the write may have gone through after all.
export async function readReleasesAgain(client: QueryClient): Promise<void> {
  await Promise.all([
    client.invalidateQueries({ queryKey: releasesQuery.queryKey, exact: true }),
    refreshReleaseNews(client),
  ]);
}

// A write that did not happen, or of which no answer says whether it did.
type Failure =
  // A server fault, or a refusal with no words of its own.
  | { kind: "error" }
  // No answer at all.
  | { kind: "unreachable" };

export type CheckReleasesResult =
  // The check is started, or the running one joined: the state as it is now.
  | { kind: "ok"; state: ReleaseState }
  // One check a minute is started for the whole server, and this minute has had it.
  | { kind: "limited" }
  // The check is off, so nothing was contacted.
  | { kind: "off" }
  | Failure;

// checkReleases asks the server to look for a newer release now. The server answers before the
// check ends.
export async function checkReleases(): Promise<CheckReleasesResult> {
  try {
    const { data, error, response } = await api.POST("/api/settings/releases/check");
    if (data) return { kind: "ok", state: data };
    const { status } = readProblem(error, response);
    if (status === 429) return { kind: "limited" };
    return status === 409 ? { kind: "off" } : { kind: "error" };
  } catch {
    return { kind: "unreachable" };
  }
}

export type SkipReleaseResult =
  | { kind: "ok"; state: ReleaseState }
  // The version is not the offered one any more, so nothing was skipped.
  | { kind: "notOffered" }
  | { kind: "off" }
  | Failure;

// skipRelease passes over the offered version, for the whole install. version is the one the page
// showed, so that a newer one which appeared meanwhile is not skipped by accident (D-30).
export async function skipRelease(version: string): Promise<SkipReleaseResult> {
  try {
    const { data, error, response } = await api.PUT("/api/settings/releases/skip", {
      body: { version },
    });
    if (data) return { kind: "ok", state: data };
    const { status, type } = readProblem(error, response);
    if (status === 409 && type === "release_not_offered") return { kind: "notOffered" };
    if (status === 409 && type === "release_check_off") return { kind: "off" };
    return { kind: "error" };
  } catch {
    return { kind: "unreachable" };
  }
}

export type UndoSkipResult =
  | { kind: "ok"; state: ReleaseState }
  // Another version is the skipped one now, so nothing was changed.
  | { kind: "notSkipped" }
  | Failure;

// undoSkip takes the skip of version back, whoever made it. version is the one the page showed, so
// that the skip of a newer one, made meanwhile, is not taken back by accident (D-30).
export async function undoSkip(version: string): Promise<UndoSkipResult> {
  try {
    const { data, error, response } = await api.DELETE("/api/settings/releases/skip", {
      params: { query: { version } },
    });
    if (data) return { kind: "ok", state: data };
    const { status, type } = readProblem(error, response);
    if (status === 409 && type === "release_not_skipped") return { kind: "notSkipped" };
    return { kind: "error" };
  } catch {
    return { kind: "unreachable" };
  }
}

export type UpdateReleaseSettingsResult =
  | { kind: "ok"; state: ReleaseState }
  // TIERPLAN_RELEASE_CHECK fixes the switch: every write is refused, the fixed value too.
  | { kind: "locked" }
  | Failure;

// updateReleaseSettings turns the check for new TierPlan releases on or off, for the whole server.
export async function updateReleaseSettings(
  enabled: boolean,
): Promise<UpdateReleaseSettingsResult> {
  try {
    const { data, error, response } = await api.PUT("/api/settings/releases", {
      body: { enabled },
    });
    if (data) return { kind: "ok", state: data };
    const { status, type } = readProblem(error, response);
    if (status === 409 && type === "release_check_locked") return { kind: "locked" };
    return { kind: "error" };
  } catch {
    return { kind: "unreachable" };
  }
}
