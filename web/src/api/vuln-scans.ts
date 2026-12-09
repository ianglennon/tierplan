// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import {
  type QueryClient,
  QueryObserver,
  queryOptions,
  useMutation,
  useQueryClient,
} from "@tanstack/react-query";

import { api } from "@/api/client";
import { readProblem } from "@/api/problem";
import { listKey } from "@/api/resources";
import type { components } from "@/api/schema";
import { useT } from "@/i18n/use-t";
import { toastError, toastInfo, toastSuccess } from "@/lib/toast";

export type VulnScanJob = components["schemas"]["VulnScanJobBody"];
export type VulnScanStarted = components["schemas"]["VulnScanStartedBody"];

// What a press of Scan now asks to scan (D-14): one image on one platform, every image of a stack, or
// every image of the environment.
export type ScanTarget =
  | { kind: "image"; image: string; platform?: string }
  | { kind: "stack"; stack: string }
  | { kind: "environment" };

type StartBody = components["schemas"]["VulnScanStartBody"];

function startBodyOf(target: ScanTarget): StartBody {
  switch (target.kind) {
    case "image":
      return target.platform
        ? { image: target.image, platform: target.platform }
        : { image: target.image };
    case "stack":
      return { stack: target.stack };
    default:
      return { all: true };
  }
}

function targetKey(target: ScanTarget): string {
  switch (target.kind) {
    case "image":
      return `image:${target.image}@${target.platform ?? ""}`;
    case "stack":
      return `stack:${target.stack}`;
    default:
      return "environment";
  }
}

// How often a view of a running scan asks for it.
export const SCAN_JOB_POLL_MS = 2000;

// The job ID a press started, held in the query cache under the environment and the target. The cache
// outlives the menu or page that pressed, so a person who leaves and comes back sees the scan again.
// The key is not under ["env", envId, "vulns"], so the refresh a finished scan asks for leaves it alone.
export function scanJobKey(envId: string, target: ScanTarget) {
  return ["env", envId, "vuln-scan-job", targetKey(target)] as const;
}

function scanReportedKey(envId: string, jobId: string) {
  return ["env", envId, "vuln-scan-reported", jobId] as const;
}

function scanJobDetailKey(envId: string, jobId: string) {
  return ["env", envId, "vuln-scan-jobs", jobId] as const;
}

export function isFinalScanState(state: VulnScanJob["state"] | undefined): boolean {
  return state !== undefined && state !== "running";
}

// ScanRequestError is a scan call the server refused or never answered. status is 0 when the server
// could not be reached; type is the problem type it named (scanning_off, nothing_to_scan,
// too_many_requests, too_many_scans, invalid_scan_scope).
export class ScanRequestError extends Error {
  readonly status: number;
  readonly type?: string;
  constructor(method: string, status: number, type?: string) {
    super(`${method} vulnerability scan failed (${status})`);
    this.name = "ScanRequestError";
    this.status = status;
    this.type = type;
  }
}

// vulnScanJobQuery reads one scan job. While it reads running the read goes on every two seconds; on
// any other state it stops. The interval is a function of the job, so a job that ended never costs
// another request.
export function vulnScanJobQuery(envId: string, jobId: string) {
  return queryOptions({
    queryKey: scanJobDetailKey(envId, jobId),
    queryFn: async (): Promise<VulnScanJob> => {
      try {
        const res = await api.GET("/api/env/{envId}/vulns/scan/jobs/{jobId}", {
          params: { path: { envId, jobId } },
        });
        if (!res.data) {
          const problem = readProblem(res.error, res.response);
          throw new ScanRequestError("GET", problem.status, problem.type);
        }
        return res.data;
      } catch (e) {
        throw e instanceof ScanRequestError ? e : new ScanRequestError("GET", 0);
      }
    },
    refetchInterval: (query) => (query.state.data?.state === "running" ? SCAN_JOB_POLL_MS : false),
    // A second view of the same job (the one that pressed and the page) must not read it again at once;
    // a job that has ended never changes.
    staleTime: (query) =>
      isFinalScanState(query.state.data?.state) ? Number.POSITIVE_INFINITY : SCAN_JOB_POLL_MS / 2,
    refetchOnWindowFocus: false,
    retry: (count, error) =>
      !(error instanceof ScanRequestError && error.status === 404) && count < 3,
  });
}

// refreshAfterScan reads again what a finished scan changed: the badges and summary, the image list
// and the findings.
function refreshAfterScan(queryClient: QueryClient, envId: string) {
  void queryClient.invalidateQueries({ queryKey: ["env", envId, "vulns"] });
  void queryClient.invalidateQueries({ queryKey: listKey(envId, "images") });
  void queryClient.invalidateQueries({ queryKey: ["vulns", "findings"] });
}

type Translate = (key: string, options?: Record<string, unknown>) => string;

// reportScanFinished refreshes the lists and sends the one toast of a scan that has ended. It runs
// from the hook of a mounted view and from the follower a press leaves behind, so it keeps a mark in
// the cache per job: whichever comes first reports, the others find the mark and do nothing. The mark
// is set before anything is sent, so two reads of the final state in one turn still report once.
export function reportScanFinished(
  queryClient: QueryClient,
  envId: string,
  job: VulnScanJob,
  t: Translate,
): boolean {
  if (!isFinalScanState(job.state)) return false;
  const markKey = scanReportedKey(envId, job.id);
  if (queryClient.getQueryData(markKey) === true) return false;
  queryClient.setQueryData(markKey, true);
  refreshAfterScan(queryClient, envId);

  const items = job.items ?? [];
  const scanned = items.filter((i) => i.state === "done").length;
  const failed = items.filter((i) => i.state === "failed").length;
  const cancelled = job.state === "cancelled" || items.some((i) => i.state === "cancelled");
  if (cancelled) {
    toastInfo(t("vulns.scan.toastCancelled", { scanned }), 4000);
  } else if (failed > 0 || job.state === "failed") {
    toastError(t("vulns.scan.toastSomeFailed", { scanned, failed }));
  } else {
    toastSuccess(t("vulns.scan.toastDone", { scanned }));
  }
  return true;
}

// followScanJob keeps reading a job after the view that started it is gone. A press in a menu closes
// the menu and unmounts the control, so the control cannot be the one to see the scan end. The
// follower reads the job until it ends (or cannot be read), reports it once and lets go. It is not a
// cancel: it only reads.
function followScanJob(queryClient: QueryClient, envId: string, jobId: string, t: Translate) {
  const observer = new QueryObserver(queryClient, vulnScanJobQuery(envId, jobId));
  let unsubscribe: (() => void) | undefined;
  let finished = false;
  const done = () => {
    finished = true;
    unsubscribe?.();
  };
  unsubscribe = observer.subscribe((result) => {
    if (finished) return;
    if (result.data && isFinalScanState(result.data.state)) {
      reportScanFinished(queryClient, envId, result.data, t);
      done();
    } else if (result.isError) {
      done();
    }
  });
  if (finished) unsubscribe();
}

// useStartVulnScan starts a scan of a target. It is never retried: a person pressing again is the
// retry, and the server allows one start per person and environment every ten seconds. The toasts for
// a refused start belong to the mutation, not to a component, because a menu has unmounted by the time
// the answer comes. A started scan keeps its job ID in the cache under the environment and the target
// and is followed to its end whether or not the control is still there.
export function useStartVulnScan(envId: string) {
  const t = useT();
  const queryClient = useQueryClient();
  return useMutation<VulnScanStarted, ScanRequestError, ScanTarget & { force?: boolean }>({
    retry: false,
    mutationKey: ["env", envId, "vuln-scan-start"],
    mutationFn: async (request) => {
      try {
        const body = startBodyOf(request);
        const res = await api.POST("/api/env/{envId}/vulns/scan", {
          params: { path: { envId } },
          body: request.force ? { ...body, force: true } : body,
        });
        if (!res.data) {
          const problem = readProblem(res.error, res.response);
          throw new ScanRequestError("POST", problem.status, problem.type);
        }
        return res.data;
      } catch (e) {
        throw e instanceof ScanRequestError ? e : new ScanRequestError("POST", 0);
      }
    },
    onSuccess: (started, variables) => {
      queryClient.setQueryData(scanJobKey(envId, variables), started.jobId);
      // The summary lists the running scans: read it again so the badges say scanning.
      void queryClient.invalidateQueries({ queryKey: ["env", envId, "vulns"] });
      followScanJob(queryClient, envId, started.jobId, t);
    },
    onError: (error) => {
      if (error.status === 429) {
        toastInfo(t("vulns.scan.rateLimited"));
        return;
      }
      toastError(t("vulns.scan.startFailed"));
    },
  });
}

// useCancelVulnScan asks for a running scan to stop. The result is reported by the scan's own ending,
// so this only refreshes the job to show it sooner and says so when the request failed.
export function useCancelVulnScan(envId: string) {
  const t = useT();
  const queryClient = useQueryClient();
  return useMutation<{ jobId: string }, ScanRequestError, string>({
    retry: false,
    mutationKey: ["env", envId, "vuln-scan-cancel"],
    mutationFn: async (jobId) => {
      try {
        const res = await api.POST("/api/env/{envId}/vulns/scan/jobs/{jobId}/cancel", {
          params: { path: { envId, jobId } },
        });
        if (!res.data) {
          const problem = readProblem(res.error, res.response);
          throw new ScanRequestError("POST", problem.status, problem.type);
        }
        return res.data;
      } catch (e) {
        throw e instanceof ScanRequestError ? e : new ScanRequestError("POST", 0);
      }
    },
    onSuccess: (_result, jobId) => {
      void queryClient.invalidateQueries({ queryKey: scanJobDetailKey(envId, jobId) });
    },
    onError: () => toastError(t("vulns.scan.cancelFailed")),
  });
}
