// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { queryOptions, useQuery } from "@tanstack/react-query";

import { api } from "@/api/client";
import { readProblem } from "@/api/problem";
import { LIST_REFETCH_MS } from "@/api/resources";
import type { components, paths } from "@/api/schema";
import { VulnLoadError } from "@/api/vulns";
import type { FindingsSearch } from "@/features/vulns/findings-search";

export type VulnFindings = components["schemas"]["VulnFindingsBody"];
export type VulnFindingsGroup = components["schemas"]["VulnFindingsGroupBody"];
export type VulnFindingsImage = components["schemas"]["VulnFindingsImageBody"];
export type VulnFinding = components["schemas"]["VulnFindingBody"];
export type VulnFindingIgnore = components["schemas"]["VulnFindingIgnoreBody"];
export type VulnFindingEffective = components["schemas"]["VulnEffectiveBody"];
export type VulnFindingCve = components["schemas"]["VulnFindingCVERow"];
export type VulnFindingAffected = components["schemas"]["VulnFindingAffectedBody"];
export type VulnFindingsNotice = components["schemas"]["FailedEnvironmentBody"];

type FindingsParams = NonNullable<paths["/api/vulns/findings"]["get"]["parameters"]["query"]>;

// The filters of the page as the route takes them. A value left at its default is left out of the
// request, so the request is as clean as the address bar (the page's state is the URL, D-02).
function filterParams(search: FindingsSearch): FindingsParams {
  const params: FindingsParams = {};
  if (search.group !== "image") params.group = search.group;
  if (search.env) params.env = search.env;
  if (search.severity) params.severity = search.severity;
  if (search.fixable) params.fixable = search.fixable;
  if (search.showIgnored) params.showIgnored = true;
  if (search.q) params.q = search.q;
  return params;
}

async function readFindings(query: FindingsParams): Promise<VulnFindings> {
  const { data, error, response } = await api.GET("/api/vulns/findings", { params: { query } });
  if (!data) {
    const problem = readProblem(error, response);
    throw new VulnLoadError("vulns/findings", problem.status, problem.type);
  }
  return data;
}

// The findings of every environment the user may read, for the page's filters. One request answers the
// whole page (D-01), refreshed every 30 seconds.
export function findingsQuery(search: FindingsSearch) {
  return queryOptions({
    queryKey: ["vulns", "findings", search] as const,
    queryFn: () => readFindings(filterParams(search)),
    refetchInterval: LIST_REFETCH_MS,
  });
}

export function useVulnFindings(search: FindingsSearch, options: { enabled?: boolean } = {}) {
  return useQuery({ ...findingsQuery(search), enabled: options.enabled ?? true });
}

// The finding lines of one image: the same route asked for one environment and one image key, with the
// page's filters, so the lines are the ones the row's counts were made from. It sits under the page's
// ["vulns", "findings"] key, so a refresh of the findings reads an open row again too.
export function findingLinesQuery(envId: string, key: string, search: FindingsSearch) {
  const filters = filterParams({ ...search, env: undefined, group: "image" });
  return queryOptions({
    queryKey: ["vulns", "findings", "lines", envId, key, search] as const,
    queryFn: () => readFindings({ ...filters, env: envId, key }),
    refetchInterval: LIST_REFETCH_MS,
  });
}

// useVulnFindingLines asks for the lines of one image only while its row is open.
export function useVulnFindingLines(
  envId: string,
  key: string,
  search: FindingsSearch,
  enabled: boolean,
) {
  return useQuery({ ...findingLinesQuery(envId, key, search), enabled });
}

// linesOf picks the scored finding lines of the image out of the answer to a key request.
export function linesOf(answer: VulnFindings | undefined, envId: string, key: string) {
  const image = (answer?.groups ?? [])
    .flatMap((g) => g.images ?? [])
    .find((i) => i.envId === envId && i.key === key);
  return image?.findings ?? [];
}

// unscoredLinesOf picks the unscored finding lines of the image out of the answer to a key request. The
// server puts them on the image's row of the unscored section, and also on its scored row when it has
// one. An image whose lines are all unscored, or whose scored lines the severity chip hides, has no scored
// row, so the unscored section is read first.
export function unscoredLinesOf(answer: VulnFindings | undefined, envId: string, key: string) {
  const match = (i: VulnFindingsImage) => i.envId === envId && i.key === key;
  const image =
    (answer?.unscored?.images ?? []).find(match) ??
    (answer?.groups ?? []).flatMap((g) => g.images ?? []).find(match);
  return image?.unscoredFindings ?? [];
}
