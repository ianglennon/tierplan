// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import {
  type QueryClient,
  queryOptions,
  useMutation,
  useQuery,
  useQueryClient,
} from "@tanstack/react-query";

import { api } from "@/api/client";
import { readProblem } from "@/api/problem";
import { listKey } from "@/api/resources";
import type { components } from "@/api/schema";
import { useT } from "@/i18n/use-t";
import { toastError, toastSuccess } from "@/lib/toast";

export type VulnIgnore = components["schemas"]["VulnIgnoreBody"];
export type VulnIgnoreCreate = components["schemas"]["VulnIgnoreCreate"];
export type VulnIgnoreChange = components["schemas"]["VulnIgnoreChange"];
export type IgnoreCategory = VulnIgnore["category"];

export const IGNORE_CATEGORIES: readonly IgnoreCategory[] = [
  "not_affected",
  "accepted_risk",
  "mitigated",
];

// How often the lists read again. An ignore changes only when a person changes it, and a change
// invalidates the list, so the lists are not polled.
const IGNORE_STALE_MS = 30_000;

// The query keys. The environment's own list sits under ["env", envId, "vulns"], so the refresh a scan or
// an ignore asks for reads it again with the summary; the all-environments list sits under ["vulns"].
export function envIgnoresKey(envId: string) {
  return ["env", envId, "vulns", "ignores"] as const;
}
export const ALL_IGNORES_KEY = ["vulns", "ignores"] as const;

// VulnIgnoreError is an ignore call the server refused or never answered. status is 0 when the server
// could not be reached; type is the problem type it named (ignore_exists, invalid_ignore,
// invalid_ignore_expiry, ignore_not_found, forbidden); detail is the sentence the server worded.
export class VulnIgnoreError extends Error {
  readonly status: number;
  readonly type?: string;
  readonly detail?: string;
  constructor(method: string, status: number, type?: string, detail?: string) {
    super(`${method} vulnerability ignore failed (${status})`);
    this.name = "VulnIgnoreError";
    this.status = status;
    this.type = type;
    this.detail = detail;
  }
}

function refused(method: string, res: { error?: unknown; response: Response }): VulnIgnoreError {
  const problem = readProblem(res.error, res.response);
  return new VulnIgnoreError(method, problem.status, problem.type, problem.detail);
}

async function guarded<T>(method: string, run: () => Promise<T>): Promise<T> {
  try {
    return await run();
  } catch (e) {
    throw e instanceof VulnIgnoreError ? e : new VulnIgnoreError(method, 0);
  }
}

export function envVulnIgnoresQuery(envId: string) {
  return queryOptions({
    queryKey: envIgnoresKey(envId),
    queryFn: () =>
      guarded("GET", async () => {
        const res = await api.GET("/api/env/{envId}/vulns/ignores", {
          params: { path: { envId } },
        });
        if (!res.data) throw refused("GET", res);
        return res.data.ignores ?? [];
      }),
    staleTime: IGNORE_STALE_MS,
  });
}

export const allVulnIgnoresQuery = queryOptions({
  queryKey: ALL_IGNORES_KEY,
  queryFn: () =>
    guarded("GET", async () => {
      const res = await api.GET("/api/vulns/ignores");
      if (!res.data) throw refused("GET", res);
      return res.data.ignores ?? [];
    }),
  staleTime: IGNORE_STALE_MS,
});

// useEnvVulnIgnores reads the environment's own ignores and the ignores of every environment that
// apply to it (the server lists both, each with its scope).
export function useEnvVulnIgnores(envId: string) {
  return useQuery(envVulnIgnoresQuery(envId));
}

// useAllVulnIgnores reads the ignores of every environment. Needs vulns.ignore_all, so the caller
// passes whether the signed-in user holds it and nothing is read otherwise.
export function useAllVulnIgnores(enabled: boolean) {
  return useQuery({ ...allVulnIgnoresQuery, enabled });
}

// refreshAfterIgnore reads again what an ignore changes: the environment's summary, ignore list and
// image list (badges, counts), the findings and the ignore lists. An ignore of every environment
// changes every environment, so each cached environment's summary and image list reads again.
function refreshAfterIgnore(queryClient: QueryClient, envId: string | null) {
  if (envId) {
    void queryClient.invalidateQueries({ queryKey: ["env", envId, "vulns"] });
    void queryClient.invalidateQueries({ queryKey: listKey(envId, "images") });
  } else {
    void queryClient.invalidateQueries({
      predicate: ({ queryKey }) =>
        queryKey[0] === "env" && (queryKey[2] === "vulns" || queryKey[2] === "images"),
    });
  }
  void queryClient.invalidateQueries({ queryKey: ["vulns", "findings"] });
  void queryClient.invalidateQueries({ queryKey: ALL_IGNORES_KEY });
}

// An ignore is made in one environment (envId) or in every environment (null).
export interface CreateIgnoreRequest {
  envId: string | null;
  body: VulnIgnoreCreate;
}

// useCreateVulnIgnore creates an ignore, in the environment or in every environment by the request's
// envId. Never retried: a person pressing again is the retry. The toast is the mutation's, so it is
// sent even when the dialog has gone.
export function useCreateVulnIgnore() {
  const t = useT();
  const queryClient = useQueryClient();
  return useMutation<VulnIgnore, VulnIgnoreError, CreateIgnoreRequest>({
    retry: false,
    mutationFn: ({ envId, body }) =>
      guarded("POST", async () => {
        const res = envId
          ? await api.POST("/api/env/{envId}/vulns/ignores", {
              params: { path: { envId } },
              body,
            })
          : await api.POST("/api/vulns/ignores", { body });
        if (!res.data) throw refused("POST", res);
        return res.data;
      }),
    onSuccess: (created, { envId }) => {
      toastSuccess(t("vulns.ignore.toast", { id: created.vulnId }));
      refreshAfterIgnore(queryClient, envId);
    },
  });
}

export interface UpdateIgnoreRequest {
  ignore: VulnIgnore;
  body: VulnIgnoreChange;
}

// useUpdateVulnIgnore changes an ignore's category, reason and expiry; its scope never changes. The
// route follows the ignore's own scope.
export function useUpdateVulnIgnore() {
  const queryClient = useQueryClient();
  return useMutation<VulnIgnore, VulnIgnoreError, UpdateIgnoreRequest>({
    retry: false,
    mutationFn: ({ ignore, body }) =>
      guarded("PATCH", async () => {
        const res = ignore.envId
          ? await api.PATCH("/api/env/{envId}/vulns/ignores/{id}", {
              params: { path: { envId: ignore.envId, id: ignore.id } },
              body,
            })
          : await api.PATCH("/api/vulns/ignores/{id}", {
              params: { path: { id: ignore.id } },
              body,
            });
        if (!res.data) throw refused("PATCH", res);
        return res.data;
      }),
    onSuccess: (_changed, { ignore }) => refreshAfterIgnore(queryClient, ignore.envId),
  });
}

// useDeleteVulnIgnore removes an ignore, so what it hid shows again. The toasts are the mutation's: the
// confirmation closes as soon as it is pressed, so the dialog cannot be the one to report.
export function useDeleteVulnIgnore() {
  const t = useT();
  const queryClient = useQueryClient();
  return useMutation<void, VulnIgnoreError, VulnIgnore>({
    retry: false,
    mutationFn: (ignore) =>
      guarded("DELETE", async () => {
        const res = ignore.envId
          ? await api.DELETE("/api/env/{envId}/vulns/ignores/{id}", {
              params: { path: { envId: ignore.envId, id: ignore.id } },
            })
          : await api.DELETE("/api/vulns/ignores/{id}", {
              params: { path: { id: ignore.id } },
            });
        if (res.error !== undefined || !res.response.ok) throw refused("DELETE", res);
      }),
    onSuccess: (_void, ignore) => {
      toastSuccess(t("vulns.ignore.toastRemoved"));
      refreshAfterIgnore(queryClient, ignore.envId);
    },
    onError: () => toastError(t("vulns.ignore.removeFailed")),
  });
}
