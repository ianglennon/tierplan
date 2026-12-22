// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { describe, expect, it } from "vitest";

import { lockOfProblem } from "@/api/operation-lock";
import type { StackLock } from "@/api/stacks";

// The one reader of a 409 operation_locked (plan 48-19, D-10; see the server's operationLocked).

const started = "2026-12-22T10:00:00Z";

const read = (fields: Record<string, string>) =>
  lockOfProblem((location) => fields[location] ?? "");

const none = { stackId: "", stackName: "", jobId: "", startedAt: started, startedBy: "" };

describe("lockOfProblem", () => {
  it.each<[string, Record<string, string>, StackLock]>([
    [
      "a stack operation, which names no kind",
      { stack: "shop", stackId: "s1", job: "j1", started },
      { ...none, kind: "deploy", stackName: "shop", stackId: "s1", jobId: "j1" },
    ],
    [
      "the janitor",
      { kind: "janitor", runId: "r9", job: "j9", started },
      { ...none, kind: "janitor", runId: "r9", jobId: "j9" },
    ],
    [
      "a Services-page write",
      { kind: "service_write", workload: "api", job: "j2", started },
      { ...none, kind: "service_write", workload: "api", jobId: "j2" },
    ],
    [
      "an image update",
      { kind: "image_update", workload: "web", job: "j3", started },
      { ...none, kind: "image_update", workload: "web", jobId: "j3" },
    ],
    [
      "an ingress change",
      { kind: "ingress", job: "j4", started },
      { ...none, kind: "ingress", jobId: "j4" },
    ],
    [
      "a delete of unused images",
      { kind: "image_delete", started },
      { ...none, kind: "image_delete" },
    ],
    [
      "a kind the page does not know",
      { kind: "something_new", stack: "shop", started },
      { ...none, kind: "deploy", stackName: "shop" },
    ],
  ])("reads %s", (_, fields, want) => {
    expect(read(fields)).toEqual(want);
  });
});
