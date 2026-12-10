// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { Check, CircleX, Minus } from "lucide-react";
import { type ReactNode, useEffect, useRef, useState } from "react";
import {
  actionError,
  isRolloutRunning,
  isServiceJobDenied,
  isServiceJobEnded,
  isServiceJobGone,
  SERVICE_JOB_FAILURES_SHOWN,
  ServiceActionError,
  ServiceJobError,
  serviceQuery,
  serviceRolloutQuery,
  useCancelServiceJob,
  useServiceJob,
} from "@/api/services";
import type { StackJobItem } from "@/api/stacks";
import { AgentUpdateNotice } from "@/components/agent-update-notice";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { Spinner } from "@/components/ui/spinner";
import { useEnvName } from "@/features/resources/use-env-name";
import { itemOf } from "@/features/service-detail/header-actions";
import { editRefusalOf } from "@/features/service-editor/edit-refusal";
import type { StagedKind } from "@/features/service-editor/staged";
import { ForceUpdateDialog } from "@/features/services/force-update-dialog";
import { RollbackDialog } from "@/features/services/rollback-dialog";
import { RolloutProgress } from "@/features/services/rollout-progress";
import { overrideKeysOf, scanRefusalOf } from "@/features/vulns/scan-refusal";
import { ScanRefusalAlert } from "@/features/vulns/scan-refusal-alert";
import { SCAN_STEP, ScanStepRows, SKIP_GATE_OFF } from "@/features/vulns/scan-step-rows";
import { VulnOverrideDialog } from "@/features/vulns/vuln-override-dialog";
import { usePermission } from "@/hooks/use-me";
import { useNeeds } from "@/hooks/use-needs";
import { useT } from "@/i18n/use-t";

// How long, after an update was accepted, the page waits for the swarm to start it before it
// reads the update once more. An object so a test can shorten it.
export const applyTiming = { settleMs: 2000 };

type StepState = "waiting" | "working" | "done" | "failed" | "skipped" | "cancelled";

interface ApplyProgressProps {
  envId: string;
  // The service being updated, or, for a create, the one that was made (empty until it is).
  serviceId: string;
  // Whether the service is being made or changed. A new service has no rolling update to follow.
  mode?: "edit" | "create";
  // The service's name. Text from Docker, drawn as text.
  name: string;
  // Where the apply request is: out, accepted, or refused.
  status: "pending" | "success" | "error";
  error?: ServiceActionError;
  // Whether the image is looked up before the update: it is when the image changed.
  lookup: boolean;
  // The objects the apply creates before the service, in the order it creates them.
  objects?: readonly { kind: StagedKind; name: string }[];
  // The job a gated create or edit started, when the answer named one: the steps then follow the
  // job (the image, the scan, the write) and not the request, which was only the start of it.
  jobId?: string;
  // Called once, when the job ends done: the page clears what it kept for a resend and says so.
  onJobDone?: () => void;
  // Sends the refused write again with the override the person gave. It resolves once the server
  // accepted the resend and rejects with the ServiceActionError when it refused it, so the dialog
  // stays open with the reason typed.
  onOverride?: (reason: string, keys: string[]) => Promise<void>;
  // Back to the editor, with the edits kept.
  onBack: () => void;
  // Leave the editor for the service.
  onClose: () => void;
  // Load the service again and start over from what it is now.
  onReload: () => void;
}

function StepMark({ state }: { state: StepState }) {
  switch (state) {
    case "working":
      return <Spinner aria-hidden="true" />;
    case "done":
      return <Check aria-hidden="true" className="size-4 text-status-online-text" />;
    case "failed":
      return <CircleX aria-hidden="true" className="size-4 text-destructive" />;
    case "skipped":
    case "cancelled":
    default:
      return <Minus aria-hidden="true" className="size-4 text-muted-foreground" />;
  }
}

function Step({
  label,
  state,
  children,
}: {
  label: string;
  state: StepState;
  children?: ReactNode;
}) {
  const t = useT();
  return (
    <li className="flex flex-col gap-1 text-sm">
      <span className="flex items-center gap-2">
        <StepMark state={state} />
        <span className="min-w-0 break-words">{label}</span>
        <span className="text-muted-foreground">{t(`specEditor.apply.status.${state}`)}</span>
      </span>
      {children}
    </li>
  );
}

// stateOfItem is the state of a step from the job item behind it: an item that was skipped was not
// run, and one that was cancelled was stopped by a person.
function stateOfItem(item: StackJobItem | undefined): StepState {
  switch (item?.state) {
    case "running":
      return "working";
    case "done":
      return "done";
    case "failed":
      return "failed";
    case "skipped":
      return "skipped";
    case "cancelled":
      return "cancelled";
    default:
      return "waiting";
  }
}

// ApplyProgress is the third state of the editor (D-03): the steps of the update in order (the
// image, each object made first, the service), each with its state as a word beside its mark, and
// then the real rolling update. The server does all of it in one request, so a pending request shows
// the first step working and the rest waiting, and a refusal says which step it stopped at and what
// became of the objects it had made: removed again, or named when they could not be. Nothing is
// retried (P2 D-42): a refusal is worded where it happened, with the way back to the editor and the
// way out of it.
export function ApplyProgress({
  envId,
  serviceId,
  mode = "edit",
  name,
  status: requestStatus,
  error: requestError,
  lookup,
  objects = [],
  jobId,
  onJobDone,
  onOverride,
  onBack,
  onClose,
  onReload,
}: ApplyProgressProps) {
  const t = useT();
  const environment = useEnvName(envId);
  const create = mode === "create";
  const needs = useNeeds("services.control", envId);
  const mayOverride = usePermission("vulns.override", envId);
  // A request that was accepted with a job is only started: the job says how far it got.
  const job = useServiceJob(envId, requestStatus === "success" ? jobId : undefined);
  const jobMode = requestStatus === "success" && jobId !== undefined;
  const jobData = job.data;
  const jobGone = jobMode && isServiceJobGone(job.error);
  // The server will not tell this person about the job: the session lapsed or the permission went.
  const jobDenied = jobMode && isServiceJobDenied(job.error);
  // Reads that failed one after another while the job had not ended: the page says it is still trying.
  const unreachable =
    jobMode &&
    !jobGone &&
    !jobDenied &&
    !isServiceJobEnded(jobData) &&
    job.failures >= SERVICE_JOB_FAILURES_SHOWN;
  const jobDone = jobMode && jobData?.state === "done";
  const jobFailed = jobMode && isServiceJobEnded(jobData) && !jobDone;
  const status: "pending" | "success" | "error" = !jobMode
    ? requestStatus
    : jobDone
      ? "success"
      : jobFailed || jobGone || jobDenied
        ? "error"
        : "pending";
  // A failed job is worded from its problem, as the request the route would have refused is. A job
  // with none, and a scan refusal until the page words that, read as the generic failure; a job
  // that is no longer listed has an outcome nobody knows, and says so and not as a failure; a read
  // the server refuses is worded by its status, as any refused request is.
  const jobProblem = jobData?.problem;
  const error = !jobMode
    ? requestError
    : jobDenied
      ? new ServiceActionError(job.error instanceof ServiceJobError ? job.error.status : 0)
      : jobFailed
        ? jobProblem
          ? actionError(jobProblem, { status: jobProblem.status })
          : new ServiceActionError(500)
        : undefined;
  // The service made by a create is known to the job and not to the request.
  const targetId = serviceId || jobData?.serviceId || jobData?.result?.id || "";
  const doneRef = useRef(onJobDone);
  doneRef.current = onJobDone;
  const doneSaid = useRef(false);
  useEffect(() => {
    if (!jobDone || doneSaid.current) return;
    doneSaid.current = true;
    doneRef.current?.();
  }, [jobDone]);
  const detail = useQuery({ ...serviceQuery(envId, targetId), enabled: !create });
  const accepted = status === "success";
  const rollout = useQuery({
    ...serviceRolloutQuery(envId, targetId),
    enabled: accepted && !create,
  });
  const [dialog, setDialog] = useState<"rollback" | "retry" | null>(null);
  const [overriding, setOverriding] = useState(false);
  const cancel = useCancelServiceJob(envId);
  // A cancel belongs to the job it was sent for: the resend of an override starts another job in this same page, and its Cancel
  // must read as a button, not as the previous job's cancel in progress.
  const resetCancel = cancel.reset;
  // biome-ignore lint/correctness/useExhaustiveDependencies: jobId is the trigger, not a value the effect reads
  useEffect(() => {
    resetCancel();
  }, [jobId, resetCancel]);
  // The scan was over when the cancel arrived: the write is being made and can't be stopped. It is not a failure to try
  // again, and it is not a cancel in progress; the job's own steps say what comes next.
  const cancelPastScan = cancel.error?.type === "job_past_scan";
  const [settled, setSettled] = useState(false);
  const sawRunning = useRef(false);

  const state = rollout.data?.state;
  const running = isRolloutRunning(state);
  const refetch = rollout.refetch;
  useEffect(() => {
    if (!accepted || settled || state === undefined) return;
    if (running) {
      sawRunning.current = true;
      return;
    }
    if (sawRunning.current) {
      setSettled(true);
      return;
    }
    // The swarm may not have started the update when the first answer was read, and a change to
    // an update policy alone starts none. Read it once more before calling it finished.
    const timer = setTimeout(async () => {
      const again = await refetch();
      if (!isRolloutRunning(again.data?.state)) setSettled(true);
    }, applyTiming.settleMs);
    return () => clearTimeout(timer);
  }, [accepted, settled, state, running, refetch]);

  // The gate's refusal, when the job ended on one: it is worded by the refusal Alert, with the
  // override for a person who may, and not as a failure of the write.
  const scanRefusal = jobFailed ? scanRefusalOf(jobData?.items) : undefined;
  // A person stopped the scan: nothing was written, and that is no failure to word as one.
  const cancelled =
    jobFailed &&
    (jobData?.state === "cancelled" ||
      jobData?.items?.some((i) => i.id === SCAN_STEP && i.code === "cancelled"));
  const refusal =
    status === "error" && !jobGone
      ? editRefusalOf(t, error, {
          environment,
          image: "",
          name,
          action: mode === "create" ? "create" : "update",
        })
      : undefined;
  // The steps in order, each with where the request has got to: the first is working while it is
  // out; once refused, those before the one that failed are done and those after it wait.
  const items = jobData?.items ?? [];
  const imageItem = items.find((i) => i.id === "image");
  const scanItem = items.find((i) => i.id === SCAN_STEP);
  const serviceItem = items.find((i) => i.id === "service");
  // A job exists only where the scan is wired in, so its step is drawn from the start; a scan the
  // server says is not wired in is drawn not at all.
  const showScan = jobMode && scanItem?.result?.skip !== SKIP_GATE_OFF;
  const sequence: { key: string; label: string }[] = [
    ...(lookup || imageItem ? [{ key: "lookup", label: t("specEditor.apply.steps.lookup") }] : []),
    ...(showScan ? [{ key: SCAN_STEP, label: t("specEditor.apply.steps.scan") }] : []),
    ...objects.map((o) => ({
      key: `${o.kind}:${o.name}`,
      label: t(`specEditor.apply.steps.${o.kind}`, { name: o.name }),
    })),
    {
      key: "update",
      label: create
        ? t("specEditor.create.apply.step", { name })
        : t("specEditor.apply.steps.update", { name }),
    },
  ];
  const failedAt = (): number => {
    if (!refusal) return -1;
    if (refusal.step === "lookup") return sequence.findIndex((s) => s.key === "lookup");
    const first = sequence.findIndex((s) => s.key !== "lookup");
    if (refusal.denied) return first;
    if (refusal.failedObject) return sequence.findIndex((s) => s.key === refusal.failedObject);
    return sequence.length - 1;
  };
  const failed = failedAt();
  // The steps of the write itself: the objects, then the service.
  const writeKeys = sequence
    .filter((s) => s.key !== "lookup" && s.key !== SCAN_STEP)
    .map((s) => s.key);
  // Where the job stands on each step, from its items: the image, the scan, and then the write,
  // whose objects the server does not report one by one until it is over.
  const jobStateOf = (key: string): StepState => {
    if (key === "lookup") {
      if (!jobData) return jobGone ? "waiting" : "working";
      return stateOfItem(imageItem);
    }
    if (key === SCAN_STEP) {
      return scanItem?.state === "done" && scanItem.result?.skip
        ? "skipped"
        : stateOfItem(scanItem);
    }
    if (jobDone) return "done";
    const at = writeKeys.indexOf(key);
    switch (serviceItem?.state) {
      case "running":
        return at === 0 ? "working" : "waiting";
      case "skipped":
      case "cancelled":
        // The write never began: nothing of it ran.
        return "skipped";
      case "failed": {
        if (!refusal) return "waiting";
        const stopped = refusal.denied
          ? 0
          : refusal.failedObject
            ? writeKeys.indexOf(refusal.failedObject)
            : writeKeys.length - 1;
        if (at === stopped) return "failed";
        if (at > stopped) return "waiting";
        return key === "update" || at < refusal.made ? "done" : "waiting";
      }
      default:
        return "waiting";
    }
  };
  // A step that is still waiting once the request was refused, or the job ended without success,
  // will not run now: it reads Skipped, as the stack deploy console reads it. Waiting is read only
  // while the request is out or the job runs.
  const settledOf = (state: StepState): StepState =>
    state === "waiting" && (jobMode ? jobFailed : status === "error") ? "skipped" : state;
  const stateOf = (index: number, key: string): StepState => settledOf(stateOfStep(index, key));
  const stateOfStep = (index: number, key: string): StepState => {
    if (jobMode) return jobStateOf(key);
    if (status === "pending") return index === 0 ? "working" : "waiting";
    if (status === "success") return "done";
    if (key === "lookup")
      return index < failed || failed < 0 ? "done" : index === failed ? "failed" : "waiting";
    if (index === failed) return "failed";
    if (index > failed) return "waiting";
    // Before the one that failed: the lookup was done, and an object only if it was made.
    if (key === "update") return "done";
    const nth = sequence.slice(0, index).filter((s) => s.key !== "lookup").length;
    return nth < (refusal?.made ?? 0) ? "done" : "waiting";
  };
  const complete = settled && (state === "completed" || state === "none");
  const running_ = detail.data?.running ?? 0;

  return (
    <section className="flex flex-col gap-6">
      <h2 className="text-base font-semibold break-words">
        {create
          ? status === "success"
            ? t("specEditor.create.apply.done", { name })
            : t("specEditor.create.apply.title", { name })
          : t("specEditor.apply.title", { name })}
      </h2>
      <ol aria-label={t("specEditor.apply.steps.label")} className="flex flex-col gap-2">
        {sequence.map((step, i) => (
          <Step key={step.key} label={step.label} state={stateOf(i, step.key)}>
            {step.key === SCAN_STEP && scanItem ? (
              <>
                <ScanStepRows
                  step={scanItem}
                  rows={items.filter((i) => i.parent === SCAN_STEP)}
                  envId={envId}
                />
                {scanItem.state === "running" ? (
                  <p className="ms-6 text-xs text-muted-foreground break-words">
                    {t("specEditor.apply.scanWait")}
                  </p>
                ) : null}
                {scanItem.state === "running" && jobId ? (
                  <div className="ms-6 flex flex-col gap-1">
                    <div>
                      <Button
                        type="button"
                        variant="outline"
                        size="sm"
                        className="max-md:h-11"
                        aria-disabled={cancel.isPending || cancel.isSuccess || undefined}
                        onClick={() => {
                          if (!cancel.isPending && !cancel.isSuccess) cancel.mutate(jobId);
                        }}
                      >
                        {cancel.isPending || cancel.isSuccess
                          ? t("specEditor.apply.cancelling")
                          : t("specEditor.apply.cancel")}
                      </Button>
                    </div>
                    {cancel.isError && !cancelPastScan ? (
                      <p role="alert" className="text-xs text-destructive break-words">
                        {t("specEditor.apply.cancelFailed")}
                      </p>
                    ) : null}
                  </div>
                ) : null}
                {cancelPastScan ? (
                  <p role="status" className="ms-6 text-xs text-muted-foreground break-words">
                    {t("specEditor.apply.cancelPastScan")}
                  </p>
                ) : null}
              </>
            ) : null}
          </Step>
        ))}
      </ol>
      {unreachable ? (
        <p role="status" className="text-sm text-muted-foreground break-words">
          {t("specEditor.apply.unreachable")}
        </p>
      ) : null}
      {cancelled ? (
        <>
          <Alert>
            <AlertDescription className="break-words">
              {create
                ? t("specEditor.apply.createCancelled", { name })
                : t("specEditor.apply.cancelled", { name })}
            </AlertDescription>
          </Alert>
          <div className="flex flex-wrap gap-2">
            <Button type="button" variant="outline" className="max-md:h-11" onClick={onBack}>
              {t("specEditor.apply.back")}
            </Button>
            <Button type="button" variant="outline" className="max-md:h-11" onClick={onClose}>
              {t("specEditor.apply.close")}
            </Button>
          </div>
        </>
      ) : scanRefusal ? (
        <>
          <ScanRefusalAlert
            kind={create ? "create" : "edit"}
            code={scanRefusal.code}
            refusedImages={scanRefusal.images}
            threshold={scanRefusal.threshold}
            blocking={scanRefusal.blocking}
            overrideAllowed={scanRefusal.overrideAllowed}
            automatic={scanRefusal.automatic || !onOverride}
            overridable={scanRefusal.keys.length > 0}
            envId={envId}
            envName={environment}
            name={name}
            onOverride={() => setOverriding(true)}
          />
          <div className="flex flex-wrap gap-2">
            <Button type="button" variant="outline" className="max-md:h-11" onClick={onBack}>
              {t("specEditor.apply.back")}
            </Button>
            <Button type="button" variant="outline" className="max-md:h-11" onClick={onClose}>
              {t("specEditor.apply.close")}
            </Button>
          </div>
          {onOverride &&
          mayOverride &&
          scanRefusal.overrideAllowed &&
          !scanRefusal.automatic &&
          scanRefusal.keys.length > 0 ? (
            <VulnOverrideDialog
              open={overriding}
              onOpenChange={setOverriding}
              kind={create ? "create" : "edit"}
              envName={environment}
              threshold={scanRefusal.threshold}
              keys={overrideKeysOf(t, scanRefusal)}
              onConfirm={onOverride}
            />
          ) : null}
        </>
      ) : jobGone ? (
        <>
          <Alert>
            <AlertDescription className="break-words">
              {t("specEditor.apply.gone")}{" "}
              {targetId ? (
                <Link
                  to="/env/$envId/services/$serviceId"
                  params={{ envId, serviceId: targetId }}
                  className="rounded-sm text-accent-ink underline underline-offset-3"
                >
                  {t("specEditor.apply.goneService")}
                </Link>
              ) : (
                <Link
                  to="/env/$envId/services"
                  params={{ envId }}
                  className="rounded-sm text-accent-ink underline underline-offset-3"
                >
                  {t("specEditor.apply.goneServices")}
                </Link>
              )}
            </AlertDescription>
          </Alert>
          <div className="flex flex-wrap gap-2">
            <Button type="button" variant="outline" className="max-md:h-11" onClick={onBack}>
              {t("specEditor.apply.back")}
            </Button>
            <Button type="button" variant="outline" className="max-md:h-11" onClick={onClose}>
              {t("specEditor.apply.close")}
            </Button>
          </div>
        </>
      ) : refusal ? (
        <>
          {refusal.agentPolicy ? (
            <AgentUpdateNotice envId={envId} />
          ) : (
            <Alert variant="destructive">
              <CircleX aria-hidden="true" />
              <AlertDescription className="break-words">{refusal.message}</AlertDescription>
            </Alert>
          )}
          <div className="flex flex-wrap gap-2">
            {refusal.reload ? (
              <Button type="button" className="max-md:h-11" onClick={onReload}>
                {t("specEditor.apply.reload")}
              </Button>
            ) : null}
            <Button type="button" variant="outline" className="max-md:h-11" onClick={onBack}>
              {t("specEditor.apply.back")}
            </Button>
            <Button type="button" variant="outline" className="max-md:h-11" onClick={onClose}>
              {t("specEditor.apply.close")}
            </Button>
          </div>
        </>
      ) : null}
      {accepted && create ? (
        <div>
          <Button asChild className="max-md:h-11">
            <Link to="/env/$envId/services/$serviceId" params={{ envId, serviceId: targetId }}>
              {t("specEditor.apply.view")}
            </Link>
          </Button>
        </div>
      ) : null}
      {accepted && !create ? (
        <>
          <RolloutProgress
            envId={envId}
            serviceId={targetId}
            name={name}
            onRollback={() => setDialog("rollback")}
            onRetry={() => setDialog("retry")}
          />
          {complete ? (
            <div className="flex flex-col gap-1">
              <h3 className="text-base font-semibold">{t("specEditor.apply.done.title")}</h3>
              <p className="text-sm text-muted-foreground">
                {t("specEditor.apply.done.body", { name, count: running_ })}
              </p>
            </div>
          ) : null}
          <div>
            <Button asChild className="max-md:h-11">
              <Link to="/env/$envId/services/$serviceId" params={{ envId, serviceId: targetId }}>
                {t("specEditor.apply.view")}
              </Link>
            </Button>
          </div>
          {needs.allowed && detail.data ? (
            <>
              <ForceUpdateDialog
                envId={envId}
                target={itemOf(detail.data)}
                retry
                open={dialog === "retry"}
                onOpenChange={(open) => setDialog(open ? "retry" : null)}
              />
              <RollbackDialog
                envId={envId}
                target={itemOf(detail.data)}
                open={dialog === "rollback"}
                onOpenChange={(open) => setDialog(open ? "rollback" : null)}
              />
            </>
          ) : null}
        </>
      ) : null}
    </section>
  );
}
