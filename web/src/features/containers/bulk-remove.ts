// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import type { ContainerRow } from "@/api/resources";
import {
  eligibleFor,
  needsForce,
  ownKind,
  readOnlyIngress,
} from "@/features/containers/eligibility";

// What the Remove dialog says of each container, which ones a bulk remove sends, and which
// stacks will need a deploy afterwards (D-20 to D-22). The server's flags on a row only choose
// what is shown and sent: a bulk remove judges every target again.

type Translate = (key: string, options?: Record<string, unknown>) => string;

// isSent says whether a bulk remove asks for the container: removable in its state, not
// TierPlan's own, not the read-only ingress proxy, not kept, and not of a stopped stack.
export function isSent(row: ContainerRow): boolean {
  return eligibleFor("remove", row, { bulk: true }) && !row.kept && !row.stackStopped;
}

// stackName is the stack a row belongs to: a swarm stack by its namespace, a standalone one by
// its Compose project.
function stackName(row: ContainerRow): string {
  return row.stack || row.project;
}

// skipNote says why a container that is not sent stays, in the order the server judges it.
function skipNote(t: Translate, row: ContainerRow): string {
  const own = ownKind(row);
  if (own === "update_helper") return t("actions.targets.skipHelper");
  if (own !== "" || readOnlyIngress(row)) return t("actions.targets.skipOwn");
  if (row.state === "removing") return t("actions.targets.skipRemoving");
  if (row.kept) return t("actions.targets.skipKept");
  return t("actions.targets.skipStackStopped");
}

// removeNote is what a container's row in the list says about it: why it stays, or what
// matters about removing it.
export function removeNote(t: Translate, row: ContainerRow): string | undefined {
  if (!isSent(row)) return skipNote(t, row);
  if (needsForce(row)) return t("actions.targets.needsForce");
  if (row.service) return t("actions.targets.task", { service: row.service });
  return undefined;
}

// removeDetail is the line under a container's name: its stack or project and Docker's own
// status text, which holds the exit code and how long ago it stopped (D-21).
export function removeDetail(t: Translate, row: ContainerRow): string {
  const name = stackName(row);
  if (!name) return row.status;
  // A standalone TierPlan stack's containers carry it as their Compose project.
  const isStack = Boolean(
    row.stack || row.tierplanStackId || row.stackStopped || row.stackNeedsDeploy,
  );
  const group = t(isStack ? "actions.targets.stackDetail" : "actions.targets.projectDetail", {
    name,
  });
  return row.status ? t("actions.targets.detail", { group, status: row.status }) : group;
}

// deployStacks names the stacks that will need a deploy once these containers are gone, each
// once, in the order shown.
export function deployStacks(rows: readonly ContainerRow[]): string[] {
  return [...new Set(rows.filter((r) => r.stackNeedsDeploy).map(stackName))];
}

// removeReason words why a bulk remove left a container where it is, from the server's code.
// The server's own detail is never shown for these. A code every action shares answers
// undefined.
export function removeReason(
  t: Translate,
  row: ContainerRow,
  code: string | undefined,
): string | undefined {
  switch (code) {
    case "own_container":
      return t(
        row.selfKind === "update_helper"
          ? "actions.refusal.bulkRemove.update_helper"
          : "actions.refusal.bulkRemove.own_container",
      );
    case "stack_stopped":
      return t("actions.refusal.bulkRemove.stack_stopped", { name: stackName(row) });
    case "kept":
    case "update_in_progress":
    case "container_running":
    case "cannot_tell":
      return t(`actions.refusal.bulkRemove.${code}`);
    default:
      return undefined;
  }
}

// skipReason is the same for a container the page left out of the request.
export function skipReason(t: Translate, row: ContainerRow): string {
  if (readOnlyIngress(row)) return t("containers.readOnlyIngress");
  const code =
    ownKind(row) !== ""
      ? "own_container"
      : row.state === "removing"
        ? undefined
        : row.kept
          ? "kept"
          : "stack_stopped";
  return removeReason(t, row, code) ?? t("actions.refusal.bulkRemove.removing");
}
