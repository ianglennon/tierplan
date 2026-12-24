// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { queryOptions } from "@tanstack/react-query";

import { api } from "@/api/client";
import type { components } from "@/api/schema";

export type ReleaseState = components["schemas"]["ReleaseStateBody"];

// How often the state is read while a check is running.
export const CHECK_POLL_MS = 2000;

// The query key of GET /api/settings/releases/notes. It is not under the state's own key, so that a
// read of the state does not take the notes with it.
export const RELEASE_NOTES_KEY = ["settings", "release-notes"] as const;

// The ["settings", "releases"] query: what the server knows of newer TierPlan releases. Reading it
// starts no check. It is read again only while its answer says a check is running, and only while
// something on the page is showing it.
export const releasesQuery = queryOptions({
  queryKey: ["settings", "releases"],
  queryFn: async () => {
    const { data } = await api.GET("/api/settings/releases");
    if (!data) throw new Error("GET /api/settings/releases failed");
    return data;
  },
  refetchInterval: (query) => (query.state.data?.checking ? CHECK_POLL_MS : false),
});

export type CheckReleasesResult =
  // The check is started, or the running one joined: the state as it is now.
  | { kind: "ok"; state: ReleaseState }
  // Refused, a server fault, or no answer at all.
  | { kind: "error" };

// checkReleases asks the server to look for a newer release now. The server answers before the
// check ends.
export async function checkReleases(): Promise<CheckReleasesResult> {
  try {
    const { data } = await api.POST("/api/settings/releases/check");
    return data ? { kind: "ok", state: data } : { kind: "error" };
  } catch {
    return { kind: "error" };
  }
}
