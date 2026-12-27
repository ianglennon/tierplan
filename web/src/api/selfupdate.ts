// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { queryOptions } from "@tanstack/react-query";

import { api } from "@/api/client";
import type { components } from "@/api/schema";

// The key both reads of the server about its own update sit under: how it was installed, and whether
// it is ready to update. Reading the key reads both.
export const SELF_UPDATE_KEY = ["settings", "self-update"] as const;

export type InstallInfo = components["schemas"]["SelfInstallBody"];
export type ReadinessInfo = components["schemas"]["ReadinessBody"];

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

// Whether an update of this TierPlan could start at this moment. The server makes the checks at each
// request. It is read as the install is: when About is opened, when a person asks again and when the
// release on offer changes on the page (D-25, D-49).
export const readinessQuery = queryOptions({
  queryKey: [...SELF_UPDATE_KEY, "readiness"],
  queryFn: async () => {
    const { data } = await api.GET("/api/settings/update-readiness");
    if (!data) throw new Error("GET /api/settings/update-readiness failed");
    return data;
  },
  refetchOnWindowFocus: false,
  refetchOnReconnect: false,
  gcTime: 0,
});

export const selfUpdateQuery = queryOptions({
  queryKey: [...SELF_UPDATE_KEY, "state"],
  queryFn: async (): Promise<components["schemas"]["SelfUpdateBody"]> => {
    throw new Error("not written yet");
  },
});
