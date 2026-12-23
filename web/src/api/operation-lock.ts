// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import type { StackLock } from "@/api/stacks";

// The holders that are not a stack's operation: the 409 names their kind. A stack operation's names none.
const NAMED_KINDS: readonly StackLock["kind"][] = [
  "janitor",
  "service_write",
  "image_update",
  "ingress",
  "image_delete",
];

// lockOfProblem is who holds the environment, as a 409 operation_locked names it (see the server's
// operationLocked): fieldOf is what the problem named at a location, empty when it named none. A kind
// the page does not know reads as a deploy. Every page that shows a holder reads it here.
export function lockOfProblem(fieldOf: (location: string) => string): StackLock {
  const named = fieldOf("kind");
  const workload = fieldOf("workload");
  const runId = fieldOf("runId");
  return {
    kind: NAMED_KINDS.find((kind) => kind === named) ?? "deploy",
    ...(workload ? { workload } : {}),
    ...(runId ? { runId } : {}),
    stackId: fieldOf("stackId"),
    stackName: fieldOf("stack"),
    jobId: fieldOf("job"),
    startedAt: fieldOf("started"),
    startedBy: "",
  };
}
