// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { queryOptions, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useState } from "react";

import { api } from "@/api/client";
import { type ProblemField, readProblem } from "@/api/problem";
import type { components } from "@/api/schema";

export type VulnScanDefaults = components["schemas"]["VulnScanDefaultsBody"];
export type VulnScanEnvPolicy = components["schemas"]["VulnScanEnvPolicyBody"];
export type VulnScanEnvPolicyRequest = components["schemas"]["VulnScanEnvPolicyRequest"];
export type VulnSchedulePreview = components["schemas"]["VulnSchedulePreviewBody"];
export type VulnSchedulePreset = VulnScanDefaults["schedulePreset"];

// VulnPolicyError is a scan policy call the server refused or never answered. status is 0 when the
// server could not be reached; type is the problem type it named (settings_changed, invalid_schedule,
// schedule_too_frequent, policy_out_of_range); detail is the sentence it worded; fields hold what
// the problem names (changedBy).
export class VulnPolicyError extends Error {
  readonly status: number;
  readonly type?: string;
  readonly detail?: string;
  readonly fields: ProblemField[];
  constructor(
    method: string,
    status: number,
    type?: string,
    detail?: string,
    fields: ProblemField[] = [],
  ) {
    super(`${method} vulnerability scan policy failed (${status})`);
    this.name = "VulnPolicyError";
    this.status = status;
    this.type = type;
    this.detail = detail;
    this.fields = fields;
  }

  // fieldOf is what the problem named at a location, empty when it named none.
  fieldOf(location: string): string {
    return this.fields.find((f) => f.location === location)?.message ?? "";
  }
}

function failureOf(method: string, res: { error?: unknown; response: Response }) {
  const problem = readProblem(res.error, res.response);
  return new VulnPolicyError(method, problem.status, problem.type, problem.detail, problem.fields);
}

async function guarded<T>(method: string, run: () => Promise<T>): Promise<T> {
  try {
    return await run();
  } catch (e) {
    throw e instanceof VulnPolicyError ? e : new VulnPolicyError(method, 0);
  }
}

// conflictOf is who saved the policy last, as a 409 settings_changed names them. Empty when the
// server did not know the person.
export function conflictOf(err: VulnPolicyError): string {
  return err.fieldOf("changedBy");
}

// The key of the instance-wide scan defaults (Settings > Vulnerabilities). It sits outside the "env"
// keys because it belongs to no environment.
export const VULN_SCAN_DEFAULTS_KEY = ["settings", "vulns", "scan"] as const;

// The key of one environment's scan policy. The schedule previews sit under it, and it starts with
// "env", the environment and "vulns", so a change of the defaults makes it stale with the rest of the
// environment's vulnerability data.
export function vulnScanEnvPolicyKey(envId: string) {
  return ["env", envId, "vulns", "scan-policy"] as const;
}

// vulnScanDefaultsQuery is what every environment's scanning follows until the environment sets the
// field itself: on or off, the schedule, the two thresholds and the version a save must send back.
// Reading needs settings.read.
export const vulnScanDefaultsQuery = queryOptions({
  queryKey: VULN_SCAN_DEFAULTS_KEY,
  queryFn: () =>
    guarded("GET", async (): Promise<VulnScanDefaults> => {
      const res = await api.GET("/api/settings/vulns/scan");
      if (!res.data) throw failureOf("GET", res);
      return res.data;
    }),
});

// useVulnScanDefaults reads the instance-wide defaults; enabled is false for a person without
// settings.read.
export function useVulnScanDefaults(enabled = true) {
  return useQuery({ ...vulnScanDefaultsQuery, enabled });
}

// useSaveVulnScanDefaults saves the defaults (a PUT is a full replace). It is never retried (P2
// D-42). The answer replaces what the page holds, and every environment's vulnerability data is made
// stale, because the environments that follow a default now scan and judge by the new one. A save
// made against another version is 409 settings_changed, an unusable schedule 422 invalid_schedule or
// schedule_too_frequent and a threshold out of range 422 policy_out_of_range.
export function useSaveVulnScanDefaults() {
  const queryClient = useQueryClient();
  return useMutation<VulnScanDefaults, VulnPolicyError, VulnScanDefaults>({
    retry: false,
    mutationFn: (body) =>
      guarded("PUT", async () => {
        const res = await api.PUT("/api/settings/vulns/scan", { body });
        if (!res.data) throw failureOf("PUT", res);
        return res.data;
      }),
    onSuccess: (saved) => queryClient.setQueryData(VULN_SCAN_DEFAULTS_KEY, saved),
    onSettled: () =>
      queryClient.invalidateQueries({
        predicate: (q) => q.queryKey[0] === "env" && q.queryKey[2] === "vulns",
      }),
  });
}

// useVulnScanEnvPolicy reads one environment's own overrides and the policy that applies. enabled is
// false for a person who may not read the environment, and for a local one, which has no agent to
// scan with.
export function useVulnScanEnvPolicy(envId: string, enabled = true) {
  return useQuery({
    queryKey: vulnScanEnvPolicyKey(envId),
    queryFn: () =>
      guarded("GET", async (): Promise<VulnScanEnvPolicy> => {
        const res = await api.GET("/api/env/{envId}/vulns/scan/policy", {
          params: { path: { envId } },
        });
        if (!res.data) throw failureOf("GET", res);
        return res.data;
      }),
    enabled,
  });
}

// useSaveVulnScanEnvPolicy saves the environment's overrides (a PUT is a full replace: a field that
// is null follows the instance default). It is never retried. The answer is the policy as saved and
// replaces what the page holds.
export function useSaveVulnScanEnvPolicy(envId: string) {
  const queryClient = useQueryClient();
  return useMutation<VulnScanEnvPolicy, VulnPolicyError, VulnScanEnvPolicyRequest>({
    retry: false,
    mutationFn: (body) =>
      guarded("PUT", async () => {
        const res = await api.PUT("/api/env/{envId}/vulns/scan/policy", {
          params: { path: { envId } },
          body,
        });
        if (!res.data) throw failureOf("PUT", res);
        return res.data;
      }),
    onSuccess: (saved) => queryClient.setQueryData(vulnScanEnvPolicyKey(envId), saved),
    onSettled: () =>
      queryClient.invalidateQueries({
        predicate: (q) =>
          q.queryKey[0] === "env" && q.queryKey[1] === envId && q.queryKey[2] === "vulns",
      }),
  });
}

// How long after the last keystroke the server is asked what a cron expression would do.
export const VULN_SCHEDULE_DEBOUNCE_MS = 400;

export interface VulnSchedulePreviewState {
  // The server's answer for the expression as it stands now. Undefined while the person is still
  // typing, while the answer is on its way, for a blank expression and when the question failed.
  data: VulnSchedulePreview | undefined;
  // True from a keystroke until the answer to it has come.
  waiting: boolean;
}

// usePreviewVulnSchedule asks the server which times an expression would scan at, 400 ms after the
// last change. The times are the scheduler's own (it does the cron arithmetic, in the server's time
// zone, with the environment's start offset); the browser does none. It reads only, so asking again
// is harmless. enabled is false for a preset, whose times need no question.
export function usePreviewVulnSchedule(
  envId: string,
  schedule: string,
  enabled = true,
): VulnSchedulePreviewState {
  const typed = schedule.trim();
  const [settled, setSettled] = useState(typed);
  useEffect(() => {
    if (typed === settled) return;
    const id = setTimeout(() => setSettled(typed), VULN_SCHEDULE_DEBOUNCE_MS);
    return () => clearTimeout(id);
  }, [typed, settled]);
  const asking = enabled && settled !== "";
  const query = useQuery({
    queryKey: [...vulnScanEnvPolicyKey(envId), "schedule-preview", settled] as const,
    queryFn: async (): Promise<VulnSchedulePreview> => {
      const res = await api.POST("/api/env/{envId}/vulns/scan/schedule-preview", {
        params: { path: { envId } },
        body: { schedule: settled },
      });
      if (!res.data) throw failureOf("POST", res);
      return res.data;
    },
    enabled: asking,
    retry: false,
    staleTime: 30_000,
  });
  const current = typed === settled;
  return {
    data: asking && current ? query.data : undefined,
    waiting: enabled && typed !== "" && (!current || query.isFetching),
  };
}
