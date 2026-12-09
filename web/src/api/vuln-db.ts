// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { queryOptions, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";

import { api } from "@/api/client";
import { readProblem } from "@/api/problem";
import type { components } from "@/api/schema";
import { useT } from "@/i18n/use-t";
import { toastError, toastSuccess } from "@/lib/toast";

export type VulnDBStatus = components["schemas"]["VulnDBStatusBody"];
export type VulnDBMirrorSchema = components["schemas"]["VulnDBMirrorSchema"];
export type EnvVulnDB = components["schemas"]["EnvVulnDBBody"];
// How stale the server judges a DB to be. The browser never works this out from an age: the server
// holds the thresholds of the bell items, and the words follow its level (UI-SPEC S5, research G8).
export type VulnDBLevel = EnvVulnDB["level"];

// How often the status is read again while a check runs, so "Refreshing…" gives way to the result.
export const VULN_DB_POLL_MS = 2000;
// An environment's DB changes when an agent installs one, which takes minutes, so it is not polled.
const ENV_DB_STALE_MS = 60_000;

export const VULN_DB_KEY = ["vulns", "db"] as const;

export function envVulnDBKey(envId: string) {
  return ["env", envId, "vulns", "db"] as const;
}

// VulnDBError is a DB call the server refused or never answered. status is 0 when the server could
// not be reached; type is the problem type it named (forbidden, vulndb_unavailable).
export class VulnDBError extends Error {
  readonly status: number;
  readonly type?: string;
  constructor(method: string, status: number, type?: string) {
    super(`${method} vulnerability database failed (${status})`);
    this.name = "VulnDBError";
    this.status = status;
    this.type = type;
  }
}

async function guarded<T>(method: string, run: () => Promise<T>): Promise<T> {
  try {
    return await run();
  } catch (e) {
    throw e instanceof VulnDBError ? e : new VulnDBError(method, 0);
  }
}

export const vulnDBStatusQuery = queryOptions({
  queryKey: VULN_DB_KEY,
  queryFn: () =>
    guarded("GET", async (): Promise<VulnDBStatus> => {
      const res = await api.GET("/api/settings/vulns/db");
      if (!res.data) {
        const problem = readProblem(res.error, res.response);
        throw new VulnDBError("GET", problem.status, problem.type);
      }
      return res.data;
    }),
  // While a check runs the status is asked again every two seconds; at rest it is not polled.
  refetchInterval: (query) => (query.state.data?.refreshing ? VULN_DB_POLL_MS : false),
});

// useVulnDBStatus reads the mirror and its settings. Needs settings.read, so the caller passes whether
// the signed-in user holds it and nothing is read otherwise.
export function useVulnDBStatus(enabled = true) {
  return useQuery({ ...vulnDBStatusQuery, enabled });
}

// useRefreshVulnDB asks the mirror to check upstream now. Never retried: a person pressing again is the
// retry. The toasts belong to the mutation, and the status is read again so "Refreshing…" shows.
export function useRefreshVulnDB() {
  const t = useT();
  const queryClient = useQueryClient();
  return useMutation<void, VulnDBError, void>({
    retry: false,
    mutationFn: () =>
      guarded("POST", async () => {
        const res = await api.POST("/api/settings/vulns/db/refresh");
        if (!res.data) {
          const problem = readProblem(res.error, res.response);
          throw new VulnDBError("POST", problem.status, problem.type);
        }
      }),
    onSuccess: () => {
      toastSuccess(t("vulns.db.refreshStarted"));
      void queryClient.invalidateQueries({ queryKey: VULN_DB_KEY });
    },
    onError: () => toastError(t("vulns.db.refreshFailed")),
  });
}

export function envVulnDBQuery(envId: string) {
  return queryOptions({
    queryKey: envVulnDBKey(envId),
    queryFn: () =>
      guarded("GET", async (): Promise<EnvVulnDB> => {
        const res = await api.GET("/api/env/{envId}/vulns/db", { params: { path: { envId } } });
        if (!res.data) {
          const problem = readProblem(res.error, res.response);
          throw new VulnDBError("GET", problem.status, problem.type);
        }
        return res.data;
      }),
    staleTime: ENV_DB_STALE_MS,
  });
}

// useEnvVulnDB reads the DB state of one environment's agents. A local environment has no agent and no
// DB route to ask, so the caller passes enabled=false for it.
export function useEnvVulnDB(envId: string, enabled = true) {
  return useQuery({ ...envVulnDBQuery(envId), enabled });
}
