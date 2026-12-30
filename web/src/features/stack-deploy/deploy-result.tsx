// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery } from "@tanstack/react-query";
import { Link, useNavigate } from "@tanstack/react-router";
import { CircleX, Info } from "lucide-react";
import { useRef } from "react";

import { useRestoreStack } from "@/api/stack-drift";
import { useRollbackToRevision } from "@/api/stack-history";
import {
  type DeployRequestError,
  type StackJob,
  type StackJobItem,
  stackQuery,
  useRollbackStack,
} from "@/api/stacks";
import { AgentUpdateNotice } from "@/components/agent-update-notice";
import { NeedsTooltip } from "@/components/needs-tooltip";
import { useNow } from "@/components/relative-time";
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { Spinner } from "@/components/ui/spinner";
import { useEnvName } from "@/features/resources/use-env-name";
import {
  CONVERGE_SENTENCE_CODES,
  failureOf as failureWords,
  isStandalone,
} from "@/features/stack-deploy/deploy-step-list";
import { type OwnStackFacts, ownStackNeeds, ownStackWords } from "@/features/stacks/own-stack";
import { useNeeds } from "@/hooks/use-needs";
import { useT } from "@/i18n/use-t";
import { formatRelative } from "@/lib/format";
import { toastError, toastInfo } from "@/lib/toast";

const isService = (i: StackJobItem): boolean => i.kind === "service";

// servicesOf is the service rows of a job, in order.
export function servicesOf(job: StackJob): StackJobItem[] {
  return (job.items ?? []).filter(isService);
}

// runningServices is how many services the deploy took to the swarm, for the sentence under a
// finished job: a row each when the server listed them, else what the services step counted.
export function runningServices(job: StackJob): number {
  const rows = servicesOf(job);
  if (rows.length > 0) return rows.filter((r) => r.state === "done").length;
  const step = (job.items ?? []).find((it) => it.id === "services");
  return step ? Math.max(step.total, step.current) : 0;
}

// failureOf is the item a failed job stopped at: the first service or step that failed, else the
// first that did not finish.
export function failureOf(job: StackJob): StackJobItem | undefined {
  const items = job.items ?? [];
  const failed = items.filter((it) => it.state === "failed");
  return (
    failed.find(isService) ??
    failed[0] ??
    items.find((it) => it.state === "cancelled" && it.code !== "not_run")
  );
}

// updatedServices is how many services the swarm took before the deploy stopped: those it finished
// with, and those whose write it accepted but that did not settle (a timeout counts, a rejection does
// not).
export function updatedServices(job: StackJob): number {
  return servicesOf(job).filter((r) => r.state === "done" || Boolean(r.result?.action)).length;
}

// The cleanup a deploy that stopped did: the objects it created and removed again, and the ones it
// could not remove. An object a service uses stays and is not reported: it is not a failure.
export interface Cleanup {
  removed: number;
  // "network s1_front", "secret s1_tok_ab12": what stays on the swarm that TierPlan could not remove.
  stuck: string[];
  // The images pulled only for the scan that the stop removed again, and the ones it could not
  // remove, by node (D-18). The server keeps the ledger; these are what it recorded.
  scanRemoved: number;
  scanLeft: ScanLeft[];
}

// ScanLeft is the images pulled only for the scan that stay on one node.
export interface ScanLeft {
  node: string;
  images: string[];
}

// scanLeftOf reads scanPulledLeft, a JSON array of {image, node}. Anything else, bad JSON or a wrong
// shape, counts as absent: it never throws, and an entry that is not an image on a node is skipped.
function scanLeftOf(raw: string | undefined): { image: string; node: string }[] {
  if (!raw) return [];
  let parsed: unknown;
  try {
    parsed = JSON.parse(raw);
  } catch {
    return [];
  }
  if (!Array.isArray(parsed)) return [];
  const out: { image: string; node: string }[] = [];
  for (const entry of parsed) {
    if (typeof entry !== "object" || entry === null) continue;
    const { image, node } = entry as Record<string, unknown>;
    if (typeof image === "string" && image !== "" && typeof node === "string" && node !== "") {
      out.push({ image, node });
    }
  }
  return out;
}

// scanCleanupOf is the one parser of scanPulledRemoved (a count as a decimal string) and
// scanPulledLeft that a stopped run's items carry, from whichever item has them. A count that is not
// a number is 0. The left images are grouped by node in the order first seen. The update console
// reads the same keys through this.
export function scanCleanupOf(items: readonly StackJobItem[]): {
  removed: number;
  left: ScanLeft[];
} {
  let removed = 0;
  const left: ScanLeft[] = [];
  for (const it of items) {
    const count = Number.parseInt(it.result?.scanPulledRemoved ?? "", 10);
    if (Number.isFinite(count) && count > 0) removed += count;
    for (const { image, node } of scanLeftOf(it.result?.scanPulledLeft)) {
      const group = left.find((g) => g.node === node);
      if (!group) left.push({ node, images: [image] });
      else if (!group.images.includes(image)) group.images.push(image);
    }
  }
  return { removed, left };
}

export function cleanupOf(job: StackJob): Cleanup {
  const scan = scanCleanupOf(job.items ?? []);
  const out: Cleanup = { removed: 0, stuck: [], scanRemoved: scan.removed, scanLeft: scan.left };
  for (const it of job.items ?? []) {
    if (it.result?.cleaned === "true") out.removed += 1;
    else if (it.result?.left === "failed") {
      out.stuck.push(`${it.result.kind ?? ""} ${it.result.name ?? ""}`.trim());
    }
  }
  return out;
}

type Translate = (key: string, options?: Record<string, unknown>) => string;

// rollbackRefusal words a roll back the server refused. The server decides every refusal; this only
// says what it means in the page's words.
function rollbackRefusal(
  t: Translate,
  err: DeployRequestError,
  envName: string,
  stack: OwnStackFacts | undefined,
): string {
  switch (err.type) {
    case "own_stack":
      return t("ownSelf.stack.refused", ownStackWords(stack));
    case "operation_locked":
      return t("stackConverge.lock.refused", { env: envName });
    case "no_previous_version":
      return t("stackDeploy.rollback.errors.noPrevious");
    case "privileged_compose":
      return t("stackDeploy.rollback.errors.needsAdmin");
    case "compose_invalid":
    case "compose_unsupported":
    case "stack_invalid":
    case "pins_invalid":
      return t("stackDeploy.rollback.errors.invalid");
    case "too_many_deploys":
      return t("stackDeploy.rollback.errors.tooMany");
    case "target_changed":
    case "target_engine_missing":
      return t("stackDeploy.rollback.errors.target");
    case "stack_name_clash":
      return t("stackDeploy.rollback.errors.clash");
    case "ingress_refused":
      return t("stackDeploy.rollback.errors.refused");
    case "revision_not_good":
      return t("stackRollback.console.errors.notGood");
    case "revision_not_found":
      return t("stackRollback.console.errors.gone");
    case "deployed_changed":
      return t("stackRestore.review.errors.deployedChanged");
    case "no_deployed_revision":
      return t("stackRestore.review.errors.none");
  }
  if (err.status === 0) return t("stackDeploy.rollback.errors.lost");
  return t("stackDeploy.rollback.errors.generic");
}

// RollbackAction is the one-click way back after a deploy that stopped (UI-SPEC "Deploy console", D-14):
// the accent button names what it does and, under it, when that version was deployed and by whom. One
// click starts the roll back as a new job and the console is replaced by that job's. There is no
// dialog: the button already says which version it restores. With no earlier version, or for a person
// who may not deploy, it is off and says why. After a roll back that failed it reads Retry roll back.
// Nothing here rolls back by itself, and a mutation is never retried. On the stack TierPlan runs in it is off for
// everyone, with why (D-55).
export function RollbackAction({
  envId,
  stackId,
  retry,
  revision,
  restore = false,
  variant = "default",
  caption = true,
}: {
  envId: string;
  stackId: string;
  // After a roll back that failed, the button reads Retry roll back.
  retry: boolean;
  // The revision a roll back to a chosen revision restores. A retry of one restores that revision again, not
  // the version before the deployed one; left out, the roll back restores that previous version.
  revision?: number;
  // After a restore that failed: the button reads Retry restore and restores the deployed revision again, as a restore.
  restore?: boolean;
  // The accent on the console, where it is the way forward; an outline beside the other actions of the
  // stack's page.
  variant?: "default" | "outline";
  // Whether to say, under the button, when the version it restores was deployed and by whom.
  caption?: boolean;
}) {
  const t = useT();
  const envName = useEnvName(envId);
  const navigate = useNavigate();
  const stack = useQuery(stackQuery(envId, stackId));
  const needs = useNeeds("stacks.deploy", envId);
  const previous = useRollbackStack(envId, stackId);
  const chosen = useRollbackToRevision(envId, stackId);
  const restored = useRestoreStack(envId, stackId);
  const rollback = restore ? restored : revision === undefined ? previous : chosen;
  const now = useNow();
  const back = stack.data?.rollback;
  // A chosen revision is known; the server says if retention deleted it since.
  const available = revision !== undefined || Boolean(back?.available);
  // The own stack is the first reason and the permission the next; a person who may not deploy is not told about
  // versions.
  const own = ownStackNeeds(t, stack.data);
  const reason = own
    ? own.reason
    : !needs.allowed
      ? needs.reason
      : available
        ? undefined
        : t("stackDeploy.rollback.noPrevious");
  const label = t(
    restore
      ? "stackRestore.console.retry"
      : retry
        ? "stackDeploy.rollback.retry"
        : "stackDeploy.rollback.action",
  );

  // A second click that lands before the page has drawn the first one's pending state sends nothing.
  const sending = useRef(false);
  function start() {
    if (sending.current) return;
    sending.current = true;
    const callbacks = {
      onSettled: () => {
        sending.current = false;
      },
      onSuccess: ({ jobId }: { jobId: string }) =>
        // Replace, so Back leaves the console and does not return to the one that failed.
        void navigate({
          to: "/env/$envId/stacks/$stackId/deploys/$jobId",
          params: { envId, stackId, jobId },
          replace: true,
        }),
      onError: (err: DeployRequestError) => {
        const message = rollbackRefusal(t, err, envName, stack.data);
        if (err.type === "no_previous_version") toastInfo(message);
        else toastError(message);
      },
    };
    if (restore && revision !== undefined) restored.mutate({ revision }, callbacks);
    else if (revision === undefined) previous.mutate(undefined, callbacks);
    else chosen.mutate({ revision }, callbacks);
  }

  const button = (
    <Button
      type="button"
      variant={variant}
      className="max-md:h-11"
      disabled={rollback.isPending}
      onClick={start}
    >
      {rollback.isPending ? <Spinner aria-hidden="true" /> : null}
      {label}
    </Button>
  );
  const when =
    back?.deployedAt && available ? formatRelative(back.deployedAt, new Date(now), t) : "";
  // The sub-caption says which revision the one-click roll back restores, when it was deployed and by whom. A
  // retry of a chosen revision restores that one, so it says nothing of the previous version.
  const named = back?.revision ? "stackRollback" : "stackDeploy.rollback";
  return (
    <div className="flex flex-col items-start gap-1">
      <NeedsTooltip reason={reason}>{button}</NeedsTooltip>
      {caption && when && revision === undefined ? (
        <span className="text-xs text-muted-foreground">
          {back?.deployedBy
            ? t(`${named}.lastDeployed`, {
                time: when,
                user: back.deployedBy,
                revision: back.revision,
              })
            : t(`${named}.lastDeployedAnon`, { time: when, revision: back?.revision })}
        </span>
      ) : null}
    </div>
  );
}

interface DeployResultProps {
  job: StackJob;
  envId: string;
  stackId: string;
  name: string;
  envName: string;
}

// CleanupReport is the second part of a stopped deploy's account: how many of the objects it created
// were removed again, and which it could not remove and where the person removes them. A cancel
// words the first part itself and shows only the second. The images pulled only for the scan are
// reported in both modes, since the cancel's own words do not cover them (D-18); a removal that
// failed is reported here and does not change how the outcome reads. Image and node names are text.
export function CleanupReport({
  cleanup,
  stuckOnly = false,
}: {
  cleanup: Cleanup;
  stuckOnly?: boolean;
}) {
  const t = useT();
  return (
    <>
      {!stuckOnly && cleanup.removed > 0 ? (
        <p className="break-words">
          {t("stackDeploy.cleanup.removed", { count: cleanup.removed })}
        </p>
      ) : null}
      {cleanup.stuck.length > 0 ? (
        <p className="break-words">
          {t("stackDeploy.cleanup.left", { list: cleanup.stuck.join(", ") })}
        </p>
      ) : null}
      {cleanup.scanRemoved > 0 ? (
        <p className="break-words">
          {t("stackDeploy.cleanup.scanRemoved", { count: cleanup.scanRemoved })}
        </p>
      ) : null}
      {cleanup.scanLeft.map((left) => (
        <p key={left.node} className="break-words">
          {t("stackDeploy.cleanup.scanLeft", { list: left.images.join(", "), node: left.node })}
        </p>
      ))}
    </>
  );
}

// DeployResult is what the console says when the job has ended: Deploy complete with what is
// running, Deploy failed (role alert) with where it stopped, or Deploy cancelled, and the ways on.
// It is drawn only once, when the job ends; the console announces the outcome through its own
// polite region. Every name and message is text.
export function DeployResult({ job, envId, stackId, name, envName }: DeployResultProps) {
  const t = useT();
  const stack = (
    <Button asChild className="max-md:h-11">
      <Link to="/env/$envId/stacks/$stackId" params={{ envId, stackId }}>
        {t("stackDeploy.openStack")}
      </Link>
    </Button>
  );
  const outline = (
    <Button asChild variant="outline" className="max-md:h-11">
      <Link to="/env/$envId/stacks/$stackId" params={{ envId, stackId }}>
        {t("stackDeploy.openStack")}
      </Link>
    </Button>
  );
  const rolledBack = job.mode === "rollback";
  // A restore puts the deployed revision back to undo drift (D-23). It is a roll back to that revision with its own words.
  const restored = job.mode === "restore";
  // For a roll back to a chosen revision, or a restore: the revision it restores, which a retry restores again, and the
  // sentence that says TierPlan recorded the attempt as a revision of its own.
  const restores = (rolledBack || restored) && job.revision ? job.revision : undefined;
  const recorded =
    (rolledBack || restored) && job.recordedRevision ? (
      <p className="break-words">
        {t("stackRollback.console.failedRecorded", { recorded: job.recordedRevision })}
      </p>
    ) : null;
  if (job.state === "done" && job.mode === "remove") {
    // A removal has no services left to count and no logs to open: it says it is done and where to go.
    return (
      <section className="flex flex-col gap-3">
        <h4 className="text-base font-semibold">{t("stackRemove.console.complete")}</h4>
        <p className="text-sm break-words">{t("stackRemove.progress.done", { name })}</p>
        <div className="flex flex-wrap gap-2">
          <Button asChild variant="outline" className="max-md:h-11">
            <Link to="/env/$envId/stacks" params={{ envId }}>
              {t("stacks.detail.gone.back")}
            </Link>
          </Button>
        </div>
      </section>
    );
  }
  if (job.state === "done" && restored && job.revision) {
    // A restore says the stack matches the deployed revision again, and where TierPlan recorded it (D-23).
    return (
      <section className="flex flex-col gap-3">
        <h4 className="text-base font-semibold">{t("stackRestore.console.complete.title")}</h4>
        <p className="text-sm break-words">
          {t("stackRestore.console.complete.body", { name, revision: job.revision })}
        </p>
        <div className="flex flex-wrap gap-2">
          {stack}
          {job.recordedRevision ? (
            <Button asChild variant="outline" className="max-md:h-11">
              <Link
                to="/env/$envId/stacks/$stackId/history"
                params={{ envId, stackId }}
                search={{ rev: job.recordedRevision }}
              >
                {t("stackRollback.console.openHistory")}
              </Link>
            </Button>
          ) : null}
        </div>
      </section>
    );
  }
  if (job.state === "done" && rolledBack && job.revision && job.recordedRevision) {
    // A roll back to a chosen revision says which revision runs and which one TierPlan recorded it as (D-04).
    return (
      <section className="flex flex-col gap-3">
        <h4 className="text-base font-semibold">{t("stackDeploy.rollback.complete.title")}</h4>
        <p className="text-sm break-words">
          {t("stackRollback.console.complete", {
            name,
            revision: job.revision,
            recorded: job.recordedRevision,
          })}
        </p>
        <div className="flex flex-wrap gap-2">
          {stack}
          <Button asChild variant="outline" className="max-md:h-11">
            <Link
              to="/env/$envId/stacks/$stackId/history"
              params={{ envId, stackId }}
              search={{ rev: job.recordedRevision }}
            >
              {t("stackRollback.console.openHistory")}
            </Link>
          </Button>
        </div>
      </section>
    );
  }
  if (job.state === "done") {
    return (
      <section className="flex flex-col gap-3">
        <h4 className="text-base font-semibold">
          {t(
            rolledBack
              ? "stackDeploy.rollback.complete.title"
              : job.mode === "start"
                ? "stackStop.console.complete"
                : "stackDeploy.complete.title",
          )}
        </h4>
        <p className="text-sm break-words">
          {t("stackDeploy.complete.body", { name, env: envName, count: runningServices(job) })}
        </p>
        <div className="flex flex-wrap gap-2">
          {stack}
          <Button asChild variant="outline" className="max-md:h-11">
            <Link to="/env/$envId/stacks/$stackId/logs" params={{ envId, stackId }}>
              {t("stackDeploy.openLogs")}
            </Link>
          </Button>
        </div>
      </section>
    );
  }
  if (job.state === "failed" || job.state === "partial") {
    const failed = failureOf(job);
    const rows = servicesOf(job);
    // With a row for each service the sentence says how far it got; without, it is the server's
    // own sentence for the step.
    const standalone = isStandalone(job.items ?? []);
    // A host its owner made read-only is the whole story: nothing was asked of it.
    const readOnly = standalone && failed?.code === "host_read_only";
    const sentence = readOnly
      ? t("actions.readOnlyHost")
      : rows.length > 0
        ? t("stackDeploy.failed.stopped", {
            step: failed?.label ?? name,
            done: updatedServices(job),
            count: rows.length,
          })
        : failed?.message
          ? failed.message
          : t("stackDeploy.failed.fallback", { step: failed?.label ?? name });
    // A service that never settled, or that the swarm gave up on, has its own sentence: why, and what
    // to do.
    const unsettled = rows.find((r) => CONVERGE_SENTENCE_CODES.has(r.code ?? ""));
    const unsettledSentence = unsettled ? failureWords(t, unsettled)?.sentence : undefined;
    const cleanup = cleanupOf(job);
    return (
      <Alert variant="destructive">
        <CircleX aria-hidden="true" />
        <AlertTitle>
          {t(
            restored
              ? "stackRestore.console.failed.title"
              : rolledBack
                ? "stackDeploy.rollback.failed.title"
                : "stackDeploy.failed.title",
          )}
        </AlertTitle>
        <AlertDescription className="flex flex-col gap-3">
          {unsettledSentence ? <p className="break-words">{unsettledSentence}</p> : null}
          <p className="break-words">{sentence}</p>
          {recorded}
          <CleanupReport cleanup={cleanup} />
          {standalone && failed?.code === "agent_policy_denied" ? (
            <AgentUpdateNotice envId={envId} />
          ) : null}
          <div className="flex flex-wrap items-start gap-2">
            <RollbackAction
              envId={envId}
              stackId={stackId}
              retry={rolledBack || restored}
              revision={restores}
              restore={restored}
            />
            <Button asChild variant="outline" className="max-md:h-11">
              <Link to="/env/$envId/stacks/$stackId/editor" params={{ envId, stackId }}>
                {t("stackDeploy.backToEditing")}
              </Link>
            </Button>
            {outline}
          </div>
        </AlertDescription>
      </Alert>
    );
  }
  if (job.state === "cancelled") {
    const stoppedAt = failureOf(job);
    const rows = servicesOf(job);
    const cleanup = cleanupOf(job);
    return (
      <Alert>
        <Info aria-hidden="true" />
        <AlertTitle>
          {t(
            restored
              ? "stackRestore.console.cancelled.title"
              : rolledBack
                ? "stackDeploy.rollback.cancelled.title"
                : "stackDeploy.cancelled.title",
          )}
        </AlertTitle>
        <AlertDescription className="flex flex-col gap-3">
          {rows.length > 0 ? (
            <p className="break-words">
              {t("stackDeploy.cancelled.stopped", {
                step: stoppedAt?.label ?? name,
                done: updatedServices(job),
                count: rows.length,
              })}
              {cleanup.removed > 0 ? ` ${t("stackDeploy.cleanup.removedCancelled")}` : ""}
            </p>
          ) : (
            <p>{t("stackDeploy.cancelled.body")}</p>
          )}
          {recorded}
          <CleanupReport cleanup={cleanup} stuckOnly />
          <div className="flex flex-wrap items-start gap-2">
            <RollbackAction
              envId={envId}
              stackId={stackId}
              retry={rolledBack || restored}
              revision={restores}
              restore={restored}
            />
            <Button asChild variant="outline" className="max-md:h-11">
              <Link to="/env/$envId/stacks/$stackId/editor" params={{ envId, stackId }}>
                {t("stackDeploy.backToEditing")}
              </Link>
            </Button>
            {outline}
          </div>
        </AlertDescription>
      </Alert>
    );
  }
  return null;
}
