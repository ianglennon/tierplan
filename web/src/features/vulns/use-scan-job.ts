// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { skipToken, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect } from "react";

import {
  isFinalScanState,
  reportScanFinished,
  type ScanTarget,
  scanJobKey,
  useCancelVulnScan,
  useStartVulnScan,
  type VulnScanJob,
  vulnScanJobQuery,
} from "@/api/vuln-scans";
import { useT } from "@/i18n/use-t";

// The job ID outlives the view that pressed: it is read from the cache and kept a while after the last
// view of it is gone.
const JOB_ID_GC_MS = 30 * 60 * 1000;

export interface ScanJobState {
  // start asks for a scan of the target. force scans every image in full.
  start: (options?: { force?: boolean }) => void;
  // cancel asks for the running scan to stop. Only a person pressing it calls this; leaving a page
  // never does.
  cancel: () => void;
  job: VulnScanJob | undefined;
  // running is true from the press until the job reads a final state.
  running: boolean;
  // queued is true while a scan runs and nothing has started yet.
  queued: boolean;
  // done and total are the images the job holds and has ended, 0 until it is read.
  done: number;
  total: number;
  // The job being followed, from the press or from the server's list of running scans.
  jobId: string | undefined;
  starting: boolean;
  cancelling: boolean;
}

// useScanJob starts, follows, cancels and reports an on-demand scan of one target (D-14). The job ID is
// held in the query cache under the environment and the target, so it outlives a menu or a page. A
// running job ID from the summary's scans list (runningJobId) takes precedence, so a page opened while
// a scan runs, also after a reload, shows its progress again with no press. The job is read every two
// seconds until it reads a final state; on that state the lists are read again and one toast is sent.
export function useScanJob(envId: string, target: ScanTarget, runningJobId?: string): ScanJobState {
  const t = useT();
  const queryClient = useQueryClient();
  const startMutation = useStartVulnScan(envId);
  const cancelMutation = useCancelVulnScan(envId);

  const cached = useQuery<string | undefined>({
    queryKey: scanJobKey(envId, target),
    queryFn: skipToken,
    staleTime: Number.POSITIVE_INFINITY,
    gcTime: JOB_ID_GC_MS,
  });
  const jobId = runningJobId || cached.data;

  const jobQuery = useQuery({
    ...vulnScanJobQuery(envId, jobId ?? ""),
    enabled: jobId !== undefined && jobId !== "",
  });
  const job = jobQuery.data;

  useEffect(() => {
    if (job && isFinalScanState(job.state)) reportScanFinished(queryClient, envId, job, t);
  }, [job, queryClient, envId, t]);

  const { mutate: startMutate } = startMutation;
  const { mutate: cancelMutate } = cancelMutation;
  const start = (options?: { force?: boolean }) =>
    startMutate({ ...target, force: options?.force });
  const cancel = () => {
    if (jobId) cancelMutate(jobId);
  };

  const following = jobId !== undefined && jobId !== "";
  const running =
    startMutation.isPending ||
    (following && (job ? !isFinalScanState(job.state) : jobQuery.isPending));
  const queued =
    running && (!job || (job.done === 0 && !(job.items ?? []).some((i) => i.state === "running")));

  return {
    start,
    cancel,
    job,
    running,
    queued,
    done: job?.done ?? 0,
    total: job?.total ?? 0,
    jobId: following ? jobId : undefined,
    starting: startMutation.isPending,
    cancelling: cancelMutation.isPending,
  };
}
