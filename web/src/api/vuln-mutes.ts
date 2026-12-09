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
import type { components } from "@/api/schema";
import { useT } from "@/i18n/use-t";
import { toastError, toastSuccess, toastSuccessWithAction } from "@/lib/toast";

export type VulnAlertMute = components["schemas"]["VulnAlertMuteBody"];

// How long the mute list is fresh. A mute changes only when a person changes it, and a change
// invalidates the list, so it is not polled.
const MUTES_STALE_MS = 30_000;

// The key of an environment's muted repositories. It sits under ["env", envId, "vulns"], so a scan or an
// ignore that refreshes the environment's vulnerability data reads the mutes again with it.
export function envMutesKey(envId: string) {
  return ["env", envId, "vulns", "mutes"] as const;
}

// The path segment that names the images with no name (the route's own rule). A repository is otherwise
// sent whole: the typed client encodes a path parameter with encodeURIComponent, so "/" goes out as
// %2F. It must not be encoded here as well, or the server would read "%252F".
export const UNNAMED_REPOSITORY_SEGMENT = "-";

export function muteSegment(repository: string): string {
  return repository === "" ? UNNAMED_REPOSITORY_SEGMENT : repository;
}

// VulnMuteError is a mute call the server refused or never answered. status is 0 when the server could
// not be reached; type is the problem type it named (invalid_repository, forbidden).
export class VulnMuteError extends Error {
  readonly status: number;
  readonly type?: string;
  constructor(method: string, status: number, type?: string) {
    super(`${method} vulnerability alert mute failed (${status})`);
    this.name = "VulnMuteError";
    this.status = status;
    this.type = type;
  }
}

export function envVulnMutesQuery(envId: string) {
  return queryOptions({
    queryKey: envMutesKey(envId),
    queryFn: async (): Promise<VulnAlertMute[]> => {
      try {
        const res = await api.GET("/api/env/{envId}/vulns/alerts/mutes", {
          params: { path: { envId } },
        });
        if (!res.data) {
          const problem = readProblem(res.error, res.response);
          throw new VulnMuteError("GET", problem.status, problem.type);
        }
        return res.data.mutes ?? [];
      } catch (e) {
        throw e instanceof VulnMuteError ? e : new VulnMuteError("GET", 0);
      }
    },
    staleTime: MUTES_STALE_MS,
  });
}

// useVulnMutes reads the repositories of an environment whose alerts are muted.
export function useVulnMutes(envId: string) {
  return useQuery(envVulnMutesQuery(envId));
}

// refreshAfterMute reads again only what a mute changes: the findings (the rows' muted flag) and the
// environment's mute list. A mute stops alerts and nothing else, so the summary and the image list, which
// feed the badges and the counts, are left alone.
function refreshAfterMute(queryClient: QueryClient, envId: string) {
  void queryClient.invalidateQueries({ queryKey: ["vulns", "findings"] });
  void queryClient.invalidateQueries({ queryKey: envMutesKey(envId) });
}

async function setMute(
  queryClient: QueryClient,
  envId: string,
  repository: string,
  muted: boolean,
): Promise<void> {
  const method = muted ? "PUT" : "DELETE";
  try {
    const params = { params: { path: { envId, repository: muteSegment(repository) } } };
    const res = muted
      ? await api.PUT("/api/env/{envId}/vulns/alerts/mutes/{repository}", params)
      : await api.DELETE("/api/env/{envId}/vulns/alerts/mutes/{repository}", params);
    if (res.error !== undefined || !res.response.ok) {
      const problem = readProblem(res.error, res.response);
      throw new VulnMuteError(method, problem.status, problem.type);
    }
  } catch (e) {
    throw e instanceof VulnMuteError ? e : new VulnMuteError(method, 0);
  }
  refreshAfterMute(queryClient, envId);
}

// What a toast calls a repository: its name, or "an image with no name" for the unnamed ones.
function repositoryLabel(repository: string, noName: string): string {
  return repository === "" ? noName : repository;
}

// useUnmuteVulnAlerts lets a repository's alerts in again. The toasts are the mutation's: the menu that
// pressed it has closed, and its Undo may come from the toast of a mute long after.
export function useUnmuteVulnAlerts(envId: string) {
  const t = useT();
  const queryClient = useQueryClient();
  return useMutation<void, VulnMuteError, string>({
    retry: false,
    mutationFn: (repository) => setMute(queryClient, envId, repository, false),
    onSuccess: (_void, repository) =>
      toastSuccess(
        t("vulns.mute.toastUnmuted", {
          repository: repositoryLabel(repository, t("vulns.mute.noName")),
        }),
      ),
    onError: () => toastError(t("vulns.mute.failed")),
  });
}

// useMuteVulnAlerts mutes a repository's alerts at once, with no dialog, and toasts with "Undo mute", which
// unmutes. A failed mute toasts the failure; the muted flag is the server's and is read again only on
// success, so a failed mute never shows "Muted".
export function useMuteVulnAlerts(envId: string) {
  const t = useT();
  const queryClient = useQueryClient();
  const unmute = useUnmuteVulnAlerts(envId);
  return useMutation<void, VulnMuteError, string>({
    retry: false,
    mutationFn: (repository) => setMute(queryClient, envId, repository, true),
    onSuccess: (_void, repository) =>
      toastSuccessWithAction(
        t("vulns.mute.toastMuted", {
          repository: repositoryLabel(repository, t("vulns.mute.noName")),
        }),
        t("vulns.mute.undo"),
        () => unmute.mutate(repository),
      ),
    onError: () => toastError(t("vulns.mute.failed")),
  });
}
