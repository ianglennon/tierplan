// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { Link } from "@tanstack/react-router";
import { Lock } from "lucide-react";

import type { StackLock } from "@/api/stacks";
import { RelativeTime } from "@/components/relative-time";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { useT } from "@/i18n/use-t";

interface OperationLockAlertProps {
  lock: StackLock;
  envId: string;
  envName: string;
}

// OperationLockAlert is the warning that another stack operation holds the environment (UI-SPEC
// "Operation lock"): only one runs at a time, and a second is refused and not queued. It names the
// stack it is running on and when it started, and Open it goes to the console of that operation, or
// to the stack when the job is not known yet. The stack's name is text. A holder that is not a stack's
// operation is worded as what it is.
export function OperationLockAlert({ lock, envId, envName }: OperationLockAlertProps) {
  const t = useT();
  if (lock.kind === "janitor")
    return <JanitorLockAlert lock={lock} envId={envId} envName={envName} />;
  if (
    lock.kind === "service_write" ||
    lock.kind === "image_update" ||
    lock.kind === "ingress" ||
    lock.kind === "image_delete"
  )
    return <WorkloadLockAlert lock={lock} envName={envName} />;
  // An adoption holds the environment before its stack exists: with no ID there is nothing to open.
  const link = !lock.stackId ? null : lock.jobId ? (
    <Link
      to="/env/$envId/stacks/$stackId/deploys/$jobId"
      params={{ envId, stackId: lock.stackId, jobId: lock.jobId }}
      className="rounded-sm text-accent-ink underline underline-offset-3"
    >
      {t("stackConverge.lock.openIt")}
    </Link>
  ) : (
    <Link
      to="/env/$envId/stacks/$stackId"
      params={{ envId, stackId: lock.stackId }}
      className="rounded-sm text-accent-ink underline underline-offset-3"
    >
      {t("stackConverge.lock.openIt")}
    </Link>
  );
  return (
    <Alert variant="warning" data-slot="operation-lock">
      <Lock aria-hidden="true" />
      <AlertDescription className="flex flex-wrap items-center gap-x-3 gap-y-1 text-status-warning-text">
        <span className="break-words">
          {t("stackConverge.lock.before", { env: envName, stack: lock.stackName })}{" "}
          <RelativeTime value={lock.startedAt} />
          {t("stackConverge.lock.after")}
        </span>
        {link}
      </AlertDescription>
    </Alert>
  );
}

// A service write, an image update, an ingress change and a delete of unused images hold the environment without being a
// stack's operation: the alert says what is being done, on which workload when there is one, and has no stack to open. The
// workload's name is text.
function WorkloadLockAlert({ lock, envName }: { lock: StackLock; envName: string }) {
  const t = useT();
  const key =
    lock.kind === "service_write"
      ? "stackConverge.lock.serviceWrite"
      : lock.kind === "image_update"
        ? "stackConverge.lock.imageUpdate"
        : lock.kind === "image_delete"
          ? "stackConverge.lock.imageDelete"
          : "stackConverge.lock.ingress";
  return (
    <Alert variant="warning" data-slot="operation-lock">
      <Lock aria-hidden="true" />
      <AlertDescription className="flex flex-wrap items-center gap-x-3 gap-y-1 text-status-warning-text">
        <span className="break-words">
          {t(key, { env: envName, workload: lock.workload ?? "" })}{" "}
          <RelativeTime value={lock.startedAt} />
          {t("stackConverge.lock.after")}
        </span>
      </AlertDescription>
    </Alert>
  );
}

// The janitor's hold names no stack: it says the janitor is cleaning the environment, and Open it goes
// to the run (when the run is known), whose page shows what it has done so far.
function JanitorLockAlert({ lock, envId, envName }: OperationLockAlertProps) {
  const t = useT();
  return (
    <Alert variant="warning" data-slot="operation-lock">
      <Lock aria-hidden="true" />
      <AlertDescription className="flex flex-wrap items-center gap-x-3 gap-y-1 text-status-warning-text">
        <span className="break-words">
          {t("janitor.lock.cleaning", { env: envName })} <RelativeTime value={lock.startedAt} />
          {t("stackConverge.lock.after")}
        </span>
        {lock.runId ? (
          <Link
            to="/env/$envId/janitor/runs/$runId"
            params={{ envId, runId: lock.runId }}
            className="rounded-sm text-accent-ink underline underline-offset-3"
          >
            {t("janitor.lock.openIt")}
          </Link>
        ) : null}
      </AlertDescription>
    </Alert>
  );
}
