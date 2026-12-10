// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery } from "@tanstack/react-query";
import { Link, useNavigate } from "@tanstack/react-router";
import { CircleX, Rocket } from "lucide-react";
import { useEffect, useRef, useState } from "react";

import {
  type CancelRequestError,
  type StackJob,
  stackQuery,
  useCancelStackJob,
  useDeployStack,
} from "@/api/stacks";
import { type UpdateTarget, useRunUpdate } from "@/api/updates";
import { LiveChip } from "@/components/live-chip";
import { NeedsTooltip } from "@/components/needs-tooltip";
import { useNow } from "@/components/relative-time";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import {
  Empty,
  EmptyContent,
  EmptyDescription,
  EmptyHeader,
  EmptyMedia,
  EmptyTitle,
} from "@/components/ui/empty";
import { Progress } from "@/components/ui/progress";
import { Skeleton } from "@/components/ui/skeleton";
import { useEnvName } from "@/features/resources/use-env-name";
import { CancelDeployDialog } from "@/features/stack-deploy/cancel-deploy-dialog";
import { DeployOutput } from "@/features/stack-deploy/deploy-output";
import {
  CleanupReport,
  cleanupOf,
  DeployResult,
  RollbackAction,
  servicesOf,
} from "@/features/stack-deploy/deploy-result";
import {
  CONVERGE_SENTENCE_CODES,
  DeployStepList,
  failureOf,
  UPDATE_STOPPED,
} from "@/features/stack-deploy/deploy-step-list";
import { useStackJob } from "@/features/stack-deploy/stack-job-stream";
import { overrideKeysOf, scanRefusalOf } from "@/features/vulns/scan-refusal";
import { ScanRefusalAlert } from "@/features/vulns/scan-refusal-alert";
import { VulnOverrideDialog } from "@/features/vulns/vuln-override-dialog";
import { useNeeds } from "@/hooks/use-needs";
import { useT } from "@/i18n/use-t";
import { formatRelative } from "@/lib/format";
import { toastError, toastInfo } from "@/lib/toast";

interface DeployConsoleProps {
  envId: string;
  stackId: string;
  jobId: string;
}

// formatElapsed words a span in seconds as "42 s", "3 min 5 s" or "1 h 2 min".
function formatElapsed(ms: number, t: (key: string, options?: Record<string, unknown>) => string) {
  const total = Math.max(0, Math.floor(ms / 1000));
  if (total < 60) return t("stackDeploy.elapsed.seconds", { count: total });
  const minutes = Math.floor(total / 60);
  if (minutes < 60) {
    return t("stackDeploy.elapsed.minutes", { minutes, seconds: total % 60 });
  }
  return t("stackDeploy.elapsed.hours", { hours: Math.floor(minutes / 60), minutes: minutes % 60 });
}

// useSecond is the current time, advancing once a second while on is true. It reads nothing aloud:
// the element that shows it is aria-live off.
function useSecond(on: boolean): number {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    if (!on) return;
    setNow(Date.now());
    const id = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(id);
  }, [on]);
  return now;
}

export function Elapsed({ job }: { job: StackJob }) {
  const t = useT();
  const running = job.state === "running";
  const now = useSecond(running);
  const start = Date.parse(job.createdAt);
  if (Number.isNaN(start)) return null;
  const end = running ? now : Date.parse(job.finishedAt);
  if (Number.isNaN(end)) return null;
  return (
    <span aria-live="off">
      {t(running ? "stackDeploy.elapsedRunning" : "stackDeploy.elapsedDone", {
        elapsed: formatElapsed(end - start, t),
      })}
    </span>
  );
}

// DeployProgress is the one bar of the console: how many of the services the deploy has taken to
// the swarm, with the count beside it. Its movement is not announced.
function DeployProgress({ job }: { job: StackJob }) {
  const t = useT();
  const rows = servicesOf(job);
  const done = rows.filter((r) => r.state === "done").length;
  const value =
    rows.length === 0 ? (job.state === "done" ? 100 : 0) : Math.round((done / rows.length) * 100);
  return (
    <div className="flex flex-col gap-1.5">
      <Progress value={value} aria-label={t("stackDeploy.progress.label")} />
      <p aria-live="off" className="text-sm text-muted-foreground">
        {t("stackDeploy.progress.text", { done, count: rows.length })}
      </p>
    </div>
  );
}

// outcomesOf are the words the console speaks when a job moves from one state to the next: a service
// that runs, a service that failed and why, and a deploy that completed, was cancelled or was refused by
// the scan gate. Working
// and waiting are not outcomes and are never spoken. A deploy that failed is not spoken here: its
// alert announces itself, once.
export function outcomesOf(
  t: (key: string, options?: Record<string, unknown>) => string,
  before: { items: ReadonlyMap<string, string>; state: string },
  job: StackJob,
): string[] {
  const out: string[] = [];
  for (const row of servicesOf(job)) {
    if (before.items.get(row.id) === row.state) continue;
    // A service the deploy did not wait for is not known to run, so it is not announced as running.
    if (row.state === "done") {
      if (row.result?.settled !== "false") {
        out.push(t("stackDeploy.announce.running", { service: row.label }));
      }
    } else if (row.state === "failed") {
      // A timeout, a stopped update and a service the swarm gave up on each have a sentence of their
      // own; Docker's words follow it.
      const why =
        CONVERGE_SENTENCE_CODES.has(row.code ?? "") || row.code === UPDATE_STOPPED
          ? failureOf(t, row)
          : undefined;
      const reason = why
        ? [why.sentence, why.words].filter(Boolean).join(" ")
        : row.detail || row.message;
      out.push(t("stackDeploy.announce.failed", { service: row.label, reason }));
    }
  }
  if (before.state === "running" && job.state === "done") {
    out.push(
      t(
        job.mode === "rollback"
          ? "stackDeploy.rollback.announce.complete"
          : job.mode === "restore"
            ? "stackRestore.console.announce"
            : job.mode === "start"
              ? "stackStop.console.announce"
              : job.mode === "remove"
                ? "stackRemove.console.announce"
                : "stackDeploy.announce.complete",
      ),
    );
  }
  if (before.state === "running" && job.state === "cancelled") {
    out.push(t("stackDeploy.announce.cancelled"));
  }
  // A deploy the scan gate refused is spoken once, by the image it is about.
  if (before.state === "running" && (job.state === "failed" || job.state === "partial")) {
    const refusal = scanRefusalOf(job.items);
    if (refusal) {
      out.push(
        t(
          refusal.code === "vuln_unverified"
            ? "stackDeploy.announce.vulnUnverified"
            : "stackDeploy.announce.vulnBlocked",
          { image: refusal.image },
        ),
      );
    }
  }
  return out;
}

// Announcer is the one polite region of the console. It speaks outcomes only, each once, as the job
// changes in front of the person; it says nothing about a job as it was when the console opened, and
// it never moves the focus. The bar, the elapsed time and every intermediate state are aria-live off.
function Announcer({ job }: { job: StackJob }) {
  const t = useT();
  const seen = useRef<{ items: Map<string, string>; state: string } | null>(null);
  const [spoken, setSpoken] = useState<string[]>([]);
  useEffect(() => {
    const before = seen.current;
    seen.current = {
      items: new Map((job.items ?? []).map((i) => [i.id, i.state])),
      state: job.state,
    };
    if (!before) return;
    const next = outcomesOf(t, before, job);
    if (next.length > 0) setSpoken((s) => [...s, ...next].slice(-50));
  }, [job, t]);
  return (
    <div data-slot="deploy-announcer" aria-live="polite" className="sr-only">
      {spoken.map((message, i) => (
        // biome-ignore lint/suspicious/noArrayIndexKey: a message is only ever added at the end
        <p key={i}>{message}</p>
      ))}
    </div>
  );
}

// RefusedResult is what the console says when the scan gate refused the deploy (GATE-02, GATE-03, S3): the
// refusal Alert with its one next step, the cleanup of what the scan pulled, and the ways on. "Override and
// deploy…" sends the job's own request again with the reason and the keys the dialog listed, and opens the new
// job with replace, so Back leaves the console and does not return to the refused one. The console builds no
// request of its own: a job started by the update route sends its updateRequest through that route. A job with
// neither was started by nobody, and is never offered an override.
function RefusedResult({
  job,
  envId,
  stackId,
  name,
  envName,
}: {
  job: StackJob;
  envId: string;
  stackId: string;
  name: string;
  envName: string;
}) {
  const t = useT();
  const navigate = useNavigate();
  const deploy = useDeployStack(envId, stackId);
  const update = useRunUpdate(envId);
  const [overriding, setOverriding] = useState(false);
  const refusal = scanRefusalOf(job.items);
  if (!refusal) return null;
  const request = job.request;
  const updateRequest = job.request ? undefined : job.updateRequest;
  const resendable = Boolean(request || updateRequest);
  // What the person started: a stack update from the review's update mode, or one the update route started,
  // is worded as an update; the job is a stack job either way.
  const kind = job.mode === "update" || updateRequest ? "update" : "deploy";

  async function resend(reason: string, keys: string[]) {
    const vulnOverride = { reason, keys };
    if (request) {
      const answer = await deploy.mutateAsync({ ...request, vulnOverride });
      void navigate({
        to: "/env/$envId/stacks/$stackId/deploys/$jobId",
        params: { envId, stackId, jobId: answer.jobId },
        replace: true,
      });
    } else if (updateRequest) {
      const answer = await update.mutateAsync({
        workload: { kind: updateRequest.kind, name: updateRequest.name } as UpdateTarget,
        expect: updateRequest.expect ?? {},
        force: updateRequest.force,
        vulnOverride,
      });
      void navigate(
        answer.stackId
          ? {
              to: "/env/$envId/stacks/$stackId/deploys/$jobId",
              params: { envId, stackId: answer.stackId, jobId: answer.jobId },
              replace: true,
            }
          : {
              to: "/env/$envId/update-jobs/$jobId",
              params: { envId, jobId: answer.jobId },
              replace: true,
            },
      );
    }
  }

  return (
    <>
      <ScanRefusalAlert
        kind={kind}
        code={refusal.code}
        refusedImages={refusal.images}
        threshold={refusal.threshold}
        blocking={refusal.blocking}
        overrideAllowed={refusal.overrideAllowed}
        automatic={refusal.automatic || !resendable}
        overridable={refusal.keys.length > 0}
        envId={envId}
        envName={envName}
        name={name}
        onOverride={() => setOverriding(true)}
      />
      <CleanupReport cleanup={cleanupOf(job)} />
      <div className="flex flex-wrap items-start gap-2">
        <RollbackAction envId={envId} stackId={stackId} retry={false} />
        <Button asChild variant="outline" className="max-md:h-11">
          <Link to="/env/$envId/stacks/$stackId/editor" params={{ envId, stackId }}>
            {t("stackDeploy.backToEditing")}
          </Link>
        </Button>
        <Button asChild variant="outline" className="max-md:h-11">
          <Link to="/env/$envId/stacks/$stackId" params={{ envId, stackId }}>
            {t("stackDeploy.openStack")}
          </Link>
        </Button>
      </div>
      {resendable && refusal.keys.length > 0 ? (
        <VulnOverrideDialog
          open={overriding}
          onOpenChange={setOverriding}
          kind={kind}
          envName={envName}
          threshold={refusal.threshold}
          keys={overrideKeysOf(t, refusal)}
          onConfirm={resend}
        />
      ) : null}
    </>
  );
}

// CancelAction is the header's Cancel deploy (UI-SPEC "Deploy console"): it opens the question and
// sends nothing. Once a cancel is on its way it reads Cancelling… and cannot be sent again. A person
// who may not deploy sees it off with the role it takes, and one whose permissions are not known yet
// sees nothing rather than a button that may turn off.
function CancelAction({
  cancelling,
  allowed,
  reason,
  onAsk,
}: {
  cancelling: boolean;
  allowed: boolean;
  reason?: string;
  onAsk: () => void;
}) {
  const t = useT();
  if (cancelling) {
    return (
      <span role="status" className="text-sm text-muted-foreground">
        {t("stackDeploy.cancel.pending")}
      </span>
    );
  }
  if (allowed) {
    return (
      <Button type="button" variant="outline" className="max-md:h-11" onClick={onAsk}>
        {t("stackDeploy.cancel.action")}
      </Button>
    );
  }
  if (!reason) return null;
  return (
    <NeedsTooltip reason={reason}>
      <Button type="button" variant="outline" className="max-md:h-11">
        {t("stackDeploy.cancel.action")}
      </Button>
    </NeedsTooltip>
  );
}

// AutoLine says what an automatic deploy deploys and what started it: "Commit 1a2b3c4, started by a poll check for
// Ada." The commit and the person are left out when the server did not say them.
function AutoLine({ job }: { job: StackJob }) {
  const t = useT();
  const trigger = t(`stackDeploy.auto.${job.trigger === "webhook" ? "webhook" : "poll"}`);
  const key = job.commit
    ? job.onBehalfOf
      ? "stackDeploy.auto.started"
      : "stackDeploy.auto.startedNoUser"
    : job.onBehalfOf
      ? "stackDeploy.auto.startedNoCommit"
      : "stackDeploy.auto.startedBare";
  return (
    <span data-slot="auto-deploy-line">
      {t(key, { commit: job.commit, trigger, user: job.onBehalfOf })}
    </span>
  );
}

// DeployConsole is the live view of a deploy (STK-07, D-13): the title and how long it has run, the
// connection, the overall progress, the steps with a row for each service, and the result. It is a
// view of a job on the server, so leaving never stops the deploy: opening it again shows the job as
// it stands and follows it from there, resuming a dropped stream without losing or repeating an event.
// The title takes the focus when the route opens, and focus never moves on its own after that.
// Every name, label and message is text.
export function DeployConsole({ envId, stackId, jobId }: DeployConsoleProps) {
  const t = useT();
  const envName = useEnvName(envId);
  const stack = useQuery(stackQuery(envId, stackId));
  const follow = useStackJob(envId, stackId, jobId);
  const now = useNow();
  const title = useRef<HTMLHeadingElement>(null);
  const name = stack.data?.name;
  const job = follow.job;

  // Cancel deploy: the dialog asks first, one cancel is sent, and the console says Cancelling…
  // until the job reports that it stopped. A cancel that did not go through, or that came too late,
  // takes the word back.
  const needs = useNeeds("stacks.deploy", envId);
  const cancel = useCancelStackJob(envId, stackId, jobId);
  const [asking, setAsking] = useState(false);
  const [cancelling, setCancelling] = useState(false);
  const sending = useRef(false);
  function confirmCancel() {
    if (sending.current) return;
    sending.current = true;
    setCancelling(true);
    cancel.mutate(undefined, {
      onError: (error: CancelRequestError) => {
        setCancelling(false);
        if (error.type === "job_finished") toastInfo(t("stackDeploy.cancel.finished"));
        else toastError(t("stackDeploy.cancel.failed"));
      },
      onSettled: () => {
        sending.current = false;
      },
    });
  }

  // Focus moves to the title once, when the route opens and the title is there.
  const titled = name !== undefined && !!job;
  useEffect(() => {
    if (titled) title.current?.focus({ preventScroll: true });
  }, [titled]);

  if (follow.gone) {
    return (
      <Empty className="border">
        <EmptyHeader>
          <EmptyMedia variant="icon">
            <Rocket aria-hidden="true" />
          </EmptyMedia>
          <EmptyTitle role="heading" aria-level={3}>
            {t("stackDeploy.gone.title")}
          </EmptyTitle>
          <EmptyDescription>{t("stackDeploy.gone.body")}</EmptyDescription>
        </EmptyHeader>
        <EmptyContent>
          <Button asChild variant="outline" className="max-md:h-11">
            <Link to="/env/$envId/stacks/$stackId" params={{ envId, stackId }}>
              {t("stackDeploy.openStack")}
            </Link>
          </Button>
        </EmptyContent>
      </Empty>
    );
  }

  if (follow.loadError) {
    return (
      <Alert variant="destructive">
        <CircleX aria-hidden="true" />
        <AlertDescription className="flex flex-wrap items-center gap-3">
          <span>{t("stackDeploy.error.title")}</span>
          <span>{t("stackDeploy.error.body")}</span>
          <Button
            type="button"
            variant="outline"
            size="sm"
            className="max-md:h-11"
            onClick={follow.reload}
          >
            {t("stackDeploy.error.retry")}
          </Button>
        </AlertDescription>
      </Alert>
    );
  }

  if (!job || name === undefined) {
    return (
      <div role="status" aria-label={t("stackDeploy.loading")} className="flex flex-col gap-3">
        <Skeleton className="h-7 w-64" />
        <Skeleton className="h-6 w-full max-w-md" />
        <Skeleton className="h-6 w-full max-w-md" />
        <Skeleton className="h-6 w-full max-w-md" />
      </div>
    );
  }

  const ended = job.state !== "running";
  // The scan step is running: a cancel now also removes what the scan pulled. The server says which
  // step runs; the console only reads it.
  const scanning = (job.items ?? []).some((it) => it.id === "scan" && it.state === "running");
  const chip =
    !ended && !follow.finished && (follow.status === "live" || follow.status === "reconnecting")
      ? follow.status
      : undefined;
  const startedAt = formatRelative(job.createdAt, new Date(now), t);
  // An automatic deploy (D-20, T-09-82): the server says what started it, so it never reads like a person's.
  const auto = job.trigger !== undefined && (job.mode === "deploy" || job.mode === "update");

  return (
    <div className="mx-auto flex w-full max-w-[960px] flex-col gap-6">
      <div className="flex flex-col gap-1">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <h3 ref={title} tabIndex={-1} className="text-xl font-semibold break-all outline-none">
            {t(
              job.mode === "restore"
                ? "stackRestore.console.title"
                : job.mode === "rollback"
                  ? job.revision
                    ? "stackRollback.console.title"
                    : "stackDeploy.rollback.title"
                  : job.mode === "start"
                    ? "stackStop.console.title"
                    : job.mode === "remove"
                      ? "stackRemove.console.title"
                      : auto
                        ? "stackDeploy.auto.title"
                        : "stackDeploy.title",
              { name, revision: job.revision },
            )}
          </h3>
          <div className="flex items-center gap-3">
            {ended ? null : (
              <CancelAction
                cancelling={cancelling}
                allowed={needs.allowed}
                reason={needs.reason}
                onAsk={() => setAsking(true)}
              />
            )}
            {chip ? <LiveChip state={chip} /> : null}
          </div>
        </div>
        <p className="text-sm text-muted-foreground">
          {auto ? <AutoLine job={job} /> : null}{" "}
          {auto || !job.startedBy
            ? t("stackDeploy.startedAnon", { time: startedAt })
            : t("stackDeploy.started", { time: startedAt, user: job.startedBy })}{" "}
          <Elapsed job={job} />
        </p>
      </div>
      <CancelDeployDialog
        open={asking}
        onOpenChange={setAsking}
        onConfirm={confirmCancel}
        scanning={scanning}
      />
      <DeployProgress job={job} />
      <DeployStepList items={job.items ?? []} envId={envId} />
      <DeployOutput
        lines={follow.output}
        failed={job.state === "failed" || job.state === "partial"}
      />
      <Announcer job={job} />
      <div className="flex flex-col gap-3">
        {ended &&
        (job.state === "failed" || job.state === "partial") &&
        scanRefusalOf(job.items) ? (
          <RefusedResult
            key={job.id}
            job={job}
            envId={envId}
            stackId={stackId}
            name={name}
            envName={envName}
          />
        ) : (
          <DeployResult job={job} envId={envId} stackId={stackId} name={name} envName={envName} />
        )}
      </div>
    </div>
  );
}
