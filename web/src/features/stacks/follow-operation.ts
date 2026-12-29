// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { type QueryClient, QueryObserver } from "@tanstack/react-query";

import { type DeployRequestError, isJobGone, type StackJob, stackJobQuery } from "@/api/stacks";

interface FollowedOperation {
  envId: string;
  stackId: string;
  jobId: string;
  // Called once when the job ended in done.
  onDone: () => void;
  // Called once when it ended any other way, with the sentence the job gave for the step that failed
  // (empty when it gave none).
  onFailed: (reason: string) => void;
}

// reasonOf is the sentence of the first item that failed: a service, or the step the stack was checked in.
export function reasonOf(job: StackJob): string {
  const failed = (job.items ?? []).find((it) => it.state === "failed" || it.state === "cancelled");
  return failed?.message ?? "";
}

// followed is the ids of the jobs this page watches or has watched. It is kept for the life of the page: the
// jobs indicator decides once per job, and forgetting an id when its watch ends would let a later read of the
// list toast the same job again.
const followed = new Set<string>();

// isFollowed says whether this page follows the job itself, so the jobs indicator, which tells a person how
// an operation ended while they were elsewhere, leaves it to the follower and an operation started here is
// told once.
export function isFollowed(jobId: string): boolean {
  return followed.has(jobId);
}

// followStackOperation watches a stop or a start until its job ends and tells the caller once. It is not
// tied to any component, so the answer still comes when the person has gone to another page or the row that
// asked has gone from the list. The job is asked for every second while it runs (stackJobQuery); a job the
// server no longer lists ends the watch without a word, because there is nothing true left to say.
export function followStackOperation(queryClient: QueryClient, op: FollowedOperation): void {
  followed.add(op.jobId);
  const observer = new QueryObserver(queryClient, stackJobQuery(op.envId, op.stackId, op.jobId));
  let ended = false;
  const unsubscribe = observer.subscribe((result) => {
    if (ended) return;
    if (result.isError && isJobGone(result.error)) {
      ended = true;
      queueMicrotask(unsubscribe);
      return;
    }
    const job = result.data;
    if (!job || job.state === "running") return;
    ended = true;
    queueMicrotask(unsubscribe);
    if (job.state === "done") op.onDone();
    else op.onFailed(reasonOf(job));
  });
}

// refusalKey is the key of the words for a stop or a start the server refused or could not reach. The words for
// TierPlan's own stack have a second set for a compose project, so a caller translates the key with ownStackWords.
export function refusalKey(error: DeployRequestError): string {
  if (error.status === 0) return "stackStop.refusal.unreachable";
  switch (error.type) {
    case "nothing_running":
    case "not_stopped":
    case "operation_locked":
    case "privileged_compose":
      return `stackStop.refusal.${error.type}`;
    case "own_stack":
      return "ownSelf.stack.refused";
    default:
      return "stackStop.refusal.other";
  }
}
