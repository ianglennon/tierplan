// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { queryOptions, useQuery } from "@tanstack/react-query";

import { api } from "@/api/client";
import { readProblem } from "@/api/problem";
import { LIST_REFETCH_MS } from "@/api/resources";
import type { components } from "@/api/schema";

export type VulnSummary = components["schemas"]["VulnSummaryBody"];
export type VulnRollup = components["schemas"]["VulnRollupBody"];
export type VulnVerdict = components["schemas"]["VulnVerdictBody"];
export type VulnCoverage = components["schemas"]["VulnCoverageBody"];
export type VulnImage = components["schemas"]["VulnImageBody"];
export type VulnImageList = components["schemas"]["VulnImageListBody"];
// The badge state of a roll-up or an image, as the server decides it.
export type VulnState = VulnRollup["state"];

// VulnLoadError is a vulnerability read the server refused or could not answer.
export class VulnLoadError extends Error {
  readonly status: number;
  readonly type?: string;
  constructor(what: string, status: number, type?: string) {
    super(`GET ${what} failed (${status})`);
    this.name = "VulnLoadError";
    this.status = status;
    this.type = type;
  }
}

// The badge data of one environment is one answer: the roll-up of every stack, service and container,
// and the environment's own (D-09). A list of 500 rows asks for it once, and each cell picks its row
// with a select, so no list makes a request per row. It sits under ["env", envId, "vulns"], so the
// refresh a finished scan or a changed ignore asks for reads it again.
export function vulnSummaryKey(envId: string) {
  return ["env", envId, "vulns", "summary"] as const;
}

export function vulnImagesKey(envId: string) {
  return ["env", envId, "vulns", "images"] as const;
}

// A cell that mounts after the first answer, such as a row a refetch added or a header beside a list, reads
// what the list already holds for half a refresh period and sends no request of its own.
const CELL_STALE_MS = LIST_REFETCH_MS / 2;

export function vulnSummaryQuery(envId: string) {
  return queryOptions({
    queryKey: vulnSummaryKey(envId),
    queryFn: async () => {
      const { data, error, response } = await api.GET("/api/env/{envId}/vulns/summary", {
        params: { path: { envId } },
      });
      if (!data) {
        const problem = readProblem(error, response);
        throw new VulnLoadError("vulns/summary", problem.status, problem.type);
      }
      return data;
    },
    refetchInterval: LIST_REFETCH_MS,
    staleTime: CELL_STALE_MS,
  });
}

export function vulnImagesQuery(envId: string) {
  return queryOptions({
    queryKey: vulnImagesKey(envId),
    queryFn: async () => {
      const { data, error, response } = await api.GET("/api/env/{envId}/vulns/images", {
        params: { path: { envId } },
      });
      if (!data) {
        const problem = readProblem(error, response);
        throw new VulnLoadError("vulns/images", problem.status, problem.type);
      }
      return data;
    },
    refetchInterval: LIST_REFETCH_MS,
    staleTime: CELL_STALE_MS,
  });
}

interface ReadOptions {
  // False for someone who may not read images on the environment: nothing is asked.
  enabled?: boolean;
}

// useVulnSummary reads the environment's summary, refetched every 30 seconds, and gives a cell the part
// it wants through select. Every cell of an environment shares the one request.
export function useVulnSummary<T = VulnSummary>(
  envId: string,
  select?: (summary: VulnSummary) => T,
  options: ReadOptions = {},
) {
  return useQuery({
    ...vulnSummaryQuery(envId),
    select: select as (summary: VulnSummary) => T,
    enabled: options.enabled ?? true,
  });
}

// useVulnImages reads the environment's image list with its verdicts and badge states, for the image
// list's cells. The same single request serves every row.
export function useVulnImages<T = VulnImageList>(
  envId: string,
  select?: (list: VulnImageList) => T,
  options: ReadOptions = {},
) {
  return useQuery({
    ...vulnImagesQuery(envId),
    select: select as (list: VulnImageList) => T,
    enabled: options.enabled ?? true,
  });
}

// What a cell reads from the summary: its row, or null when the server sent none for it. A row the
// server did not list has nothing scanned behind it; the cell words that as not scanned and never as clean.
export interface RollupPick {
  row: VulnRollup | null;
}

export type RollupKind = "stack" | "service" | "container" | "environment";

// rollupSelector picks one row of the summary: a stack or a service by name, a container by ID, or the
// environment's own.
export function rollupSelector(
  kind: RollupKind,
  name?: string,
  id?: string,
): (summary: VulnSummary) => RollupPick {
  return (summary) => {
    switch (kind) {
      case "stack":
        return { row: (summary.stacks ?? []).find((r) => r.name === name) ?? null };
      case "service":
        return { row: (summary.services ?? []).find((r) => r.name === name) ?? null };
      case "container":
        return { row: (summary.containers ?? []).find((r) => r.id === id) ?? null };
      default:
        return { row: summary.environment ?? null };
    }
  };
}

// What an image cell reads from the image list: the image, or null when the list holds none by that ID.
export interface ImagePick {
  image: VulnImage | null;
}

// imageSelector picks the image whose engine IDs include imageId.
export function imageSelector(imageId: string): (list: VulnImageList) => ImagePick {
  return (list) => ({
    image: (list.images ?? []).find((i) => (i.imageIds ?? []).includes(imageId)) ?? null,
  });
}
