// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { ChevronDown, CircleArrowUp } from "lucide-react";
import { useMemo, useState } from "react";

import { StackGitPullError, usePullStackGit } from "@/api/stack-git";
import {
  type DeployRequestError,
  type StackDetail,
  type StackState,
  useStartStack,
} from "@/api/stacks";
import { useVulnSummary, type VulnSummary } from "@/api/vulns";
import { copyText } from "@/components/copyable-code";
import { NeedsTooltip } from "@/components/needs-tooltip";
import { Button } from "@/components/ui/button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { useEnvName } from "@/features/resources/use-env-name";
import { followStackOperation, refusalKey } from "@/features/stacks/follow-operation";
import { ownStackNeeds, ownStackWords } from "@/features/stacks/own-stack";
import { RemoveStackDialog } from "@/features/stacks/remove-stack-dialog";
import { StopStackDialog } from "@/features/stacks/stop-stack-dialog";
import { StoppedAlert } from "@/features/stacks/stopped-alert";
import { UpdateImagesDialog } from "@/features/stacks/update-images-dialog";
import { UpdateConfirmDialog } from "@/features/updates/update-confirm-dialog";
import { ScanNowItem } from "@/features/vulns/scan-now";
import { usePermission } from "@/hooks/use-me";
import { useNeeds } from "@/hooks/use-needs";
import { useT } from "@/i18n/use-t";
import { toastError, toastSuccess } from "@/lib/toast";

// The states in which a stop has something to act on: a stack that is running, partly running, not running
// because something stopped it, or one the engine could not be read for. Every other state is an operation
// under way, a stack never deployed, or one already stopped.
const STOPPABLE: readonly StackState[] = [
  "running",
  "degraded",
  "not_running",
  "deploy_failed",
  "unknown",
];

// The states in which an operation is under way on the stack: Remove… waits until it has ended.
const OPERATING: readonly StackState[] = [
  "deploying",
  "rolling_back",
  "starting",
  "stopping",
  "removing",
];

export const canStop = (state: StackState) => STOPPABLE.includes(state);
export const isOperating = (state: StackState) => OPERATING.includes(state);
export const canStart = (state: StackState) => state === "stopped";
// Images can be updated where something runs to update: the states a stop acts on.
export const canUpdateImages = canStop;

type LifecycleStack = Pick<
  StackDetail,
  "id" | "envId" | "name" | "target" | "state" | "source" | "update" | "own"
>;

interface StackActionsProps {
  stack: LifecycleStack;
}

// useStackStart is the Start stack action of a stack: it asks the server to start it and follows what comes
// of it. A start that creates services again is a deploy to follow, so it opens the console; one that only
// scales opens nothing, and the answer is a toast when the job ends. A refusal is a toast, since a start has
// no dialog to keep it in. It is shared by the header, the row menu and the stopped alert.
export function useStackStart(stack: Pick<StackDetail, "id" | "envId" | "name" | "target">) {
  const t = useT();
  const queryClient = useQueryClient();
  const navigate = useNavigate();
  const mutation = useStartStack(stack.envId, stack.id);

  async function start() {
    if (mutation.isPending) return;
    try {
      const started = await mutation.mutateAsync();
      if (started.recreates) {
        // A start that creates services again is a deploy to follow in the console.
        void navigate({
          to: "/env/$envId/stacks/$stackId/deploys/$jobId",
          params: { envId: stack.envId, stackId: stack.id, jobId: started.jobId },
        });
        return;
      }
      followStackOperation(queryClient, {
        envId: stack.envId,
        stackId: stack.id,
        jobId: started.jobId,
        onDone: () => toastSuccess(t("stackStop.toast.started", { name: stack.name })),
        onFailed: (reason) =>
          toastError(
            reason
              ? t("stackStop.toast.startFailed", { name: stack.name, reason })
              : t("stackStop.toast.startFailedNoReason", { name: stack.name }),
          ),
      });
    } catch (e) {
      const reason = t(refusalKey(e as DeployRequestError), ownStackWords(stack));
      toastError(t("stackStop.toast.startFailed", { name: stack.name, reason }));
    }
  }

  return { start, pending: mutation.isPending };
}

// The words for why a pull did not happen, by the problem type the server named. The server decides; this only says
// what it means (a git failure's code is the type).
export function pullReason(
  t: (key: string, options?: Record<string, unknown>) => string,
  e: unknown,
  ref: string,
) {
  const type = e instanceof StackGitPullError ? e.type : undefined;
  switch (type) {
    case "draft_changed":
      return t("stackGit.pull.reason.draftChanged");
    case "unreachable":
    case "timeout":
    case "egress_blocked":
    case "cert_untrusted":
      return t("stackGit.pull.reason.unreachable");
    case "auth_refused":
      return t("stackGit.pull.reason.authRefused");
    case "ref_missing":
    case "commit_missing":
      return t("stackGit.pull.reason.refMissing", { ref });
    case "folder_missing":
      return t("stackGit.pull.reason.folderMissing");
    case "file_too_large":
    case "stack_too_large":
    case "too_large":
      return t("stackGit.pull.reason.tooLarge");
    default:
      return t("stackGit.pull.reason.other");
  }
}

interface PullStack {
  id: string;
  envId: string;
  git?: { ref: string } | null;
}

// usePullAndReview is what "Pull & redeploy…" and "Review update" do (D-17): fetch the newest commit of the stack's ref
// into its draft, then open the Review in deploy mode. There is one review path; a pull deploys nothing, and the Review
// shows what a deploy of that commit would change. A refusal is a toast, since the actions have no dialog to keep it in.
export function usePullAndReview(stack: PullStack) {
  const t = useT();
  const navigate = useNavigate();
  const mutation = usePullStackGit(stack.envId, stack.id);

  async function pull() {
    if (mutation.isPending) return;
    try {
      await mutation.mutateAsync();
    } catch (e) {
      const ref = stack.git?.ref ?? "";
      toastError(t("stackGit.pull.failed", { ref, reason: pullReason(t, e, ref) }));
      return;
    }
    void navigate({
      to: "/env/$envId/stacks/$stackId/review",
      params: { envId: stack.envId, stackId: stack.id },
    });
  }

  return { pull, pending: mutation.isPending };
}

// PullAndRedeployAction is a git stack's header action in the place of Deploy…: it pulls, then opens the Review. A user
// who may not deploy sees it off with the role it takes, and a user whose permissions are not known yet sees nothing
// rather than a button that may turn off.
export function PullAndRedeployAction({ stack }: { stack: PullStack }) {
  const t = useT();
  const needs = useNeeds("stacks.deploy", stack.envId);
  const { pull, pending } = usePullAndReview(stack);
  if (!needs.allowed && !needs.reason) return null;
  return (
    <NeedsTooltip reason={needs.allowed ? undefined : needs.reason}>
      <Button
        type="button"
        variant="outline"
        className="max-md:h-11"
        aria-disabled={pending}
        onClick={needs.allowed ? () => void pull() : undefined}
      >
        {pending ? t("stackGit.pull.pulling") : t("stackGit.pull.action")}
      </Button>
    </NeedsTooltip>
  );
}

// StoppedAlertWithStart is the stopped alert of a stack's page with its Start stack wired for a user who may
// deploy. Anyone else gets the alert without the button, and TierPlan's own stack gets it off with why.
export function StoppedAlertWithStart({ stack }: { stack: StackDetail }) {
  const t = useT();
  const own = ownStackNeeds(t, stack);
  const needs = useNeeds("stacks.deploy", stack.envId);
  const { start } = useStackStart(stack);
  return (
    <StoppedAlert
      stack={stack}
      blocked={own?.reason}
      onStart={!own && needs.allowed ? () => void start() : undefined}
    />
  );
}

// StackActions are the Update images…, Stop stack… and Start stack buttons of a stack's header (UI-SPEC "Stack
// page"): all outline, Stop only while there is something to stop and Start only while the stack is stopped. A
// user who may not deploy sees the one that applies off, with the role it takes; a user whose permissions are
// not known yet sees nothing rather than a button that may turn off. On the stack TierPlan runs in, everyone sees
// them off with that reason instead (D-55), and Remove… the same way.
export function StackActions({ stack }: StackActionsProps) {
  return (
    <>
      <UpdateStackAction stack={stack} />
      <UpdateImagesAction stack={stack} />
      <StopStartAction stack={stack} />
      <StackMoreMenu stack={stack} />
    </>
  );
}

// What the stack's menu reads from the environment's vulnerability summary: whether this environment can be
// scanned at all (never a local socket, never with scanning off) and the running scan of this stack, if any.
function scanOf(name: string) {
  return (summary: VulnSummary) => ({
    scannable: !summary.local && summary.scanOn,
    jobId: (summary.scans ?? []).find((j) => j.scope === "stack" && j.stack === name)?.jobId,
  });
}

// StackMoreMenu is the header's More menu (UI-SPEC "Stack page"): Copy stack name, a separator and Remove… in
// the destructive text colour. Remove… is for an Env Admin: below that it is off with the role it takes, and
// for a user whose permissions are not known yet it is not there. It is off, too, while an operation is under
// way on the stack. The dialog sits beside the menu and not in it, so it outlives the menu closing.
export function StackMoreMenu({ stack }: StackActionsProps) {
  const t = useT();
  const role = useNeeds("stacks.delete", stack.envId);
  const needs = ownStackNeeds(t, stack) ?? role;
  const gitNeeds = useNeeds("git.manage", stack.envId);
  const navigate = useNavigate();
  // An inline or adopted stack can be pointed at a repository (D-24). Only an Admin of the environment is offered it.
  const canConnect = gitNeeds.allowed && (stack.source === "inline" || stack.source === "adopted");
  const [removing, setRemoving] = useState(false);
  const operating = isOperating(stack.state);
  // Scan now needs the environment's summary to know it can run and whether it already does; someone who
  // may not read it still sees the item, off with the reason, as the server decides either way.
  const canRead = usePermission("images.read", stack.envId);
  const pick = useMemo(() => scanOf(stack.name), [stack.name]);
  const scan = useVulnSummary(stack.envId, pick, { enabled: canRead }).data;
  async function copy() {
    if (await copyText(stack.name))
      toastSuccess(t("stackRemove.actions.copied", { name: stack.name }));
  }
  return (
    <>
      <DropdownMenu>
        <DropdownMenuTrigger asChild>
          <Button
            type="button"
            variant="outline"
            className="max-md:h-11"
            aria-label={t("stackRemove.actions.more", { name: stack.name })}
          >
            {t("stackRemove.actions.moreLabel")}
            <ChevronDown aria-hidden="true" />
          </Button>
        </DropdownMenuTrigger>
        <DropdownMenuContent align="end">
          <DropdownMenuItem className="max-md:min-h-11" onSelect={() => void copy()}>
            {t("stackRemove.actions.copyName")}
          </DropdownMenuItem>
          {canConnect ? (
            <DropdownMenuItem
              className="max-md:min-h-11"
              disabled={operating}
              onSelect={() =>
                void navigate({
                  to: "/env/$envId/stacks/$stackId/connect-git",
                  params: { envId: stack.envId, stackId: stack.id },
                })
              }
            >
              {t("gitSource.convert.action")}
            </DropdownMenuItem>
          ) : null}
          {scan?.scannable === false ? null : (
            <ScanNowItem
              envId={stack.envId}
              target={{ kind: "stack", stack: stack.name }}
              runningJobId={scan?.jobId}
            />
          )}
          {needs.allowed || needs.reason ? <DropdownMenuSeparator /> : null}
          {needs.allowed ? (
            <DropdownMenuItem
              variant="destructive"
              className="max-md:min-h-11"
              disabled={operating}
              onSelect={() => setRemoving(true)}
            >
              {t("stackRemove.actions.remove")}
            </DropdownMenuItem>
          ) : needs.reason ? (
            <NeedsTooltip reason={needs.reason}>
              <DropdownMenuItem variant="destructive" className="max-md:min-h-11">
                {t("stackRemove.actions.remove")}
              </DropdownMenuItem>
            </NeedsTooltip>
          ) : null}
        </DropdownMenuContent>
      </DropdownMenu>
      {needs.allowed ? (
        <RemoveStackDialog stack={stack} open={removing} onOpenChange={setRemoving} />
      ) : null}
    </>
  );
}

// UpdateImagesAction is the header's Update images… (D-16): it opens the dialog that leads into the review of
// the chosen services. It is off, with the reason, for a user who may not deploy and for a stack with nothing
// running to update, and it is not there while an operation is under way on the stack.
function UpdateImagesAction({ stack }: StackActionsProps) {
  const t = useT();
  const own = ownStackNeeds(t, stack);
  const role = useNeeds("stacks.deploy", stack.envId);
  const needs = own ?? role;
  const [open, setOpen] = useState(false);
  if (isOperating(stack.state)) return null;
  if (!needs.allowed && !needs.reason) return null;
  const nothing = !canUpdateImages(stack.state);
  const reason = needs.allowed
    ? nothing
      ? t("stackUpdate.actions.nothing")
      : undefined
    : needs.reason;
  return (
    <>
      <NeedsTooltip reason={reason}>
        <Button
          type="button"
          variant="outline"
          className="max-md:h-11"
          onClick={() => setOpen(true)}
        >
          {t("stackUpdate.actions.update")}
        </Button>
      </NeedsTooltip>
      {needs.allowed && !nothing ? (
        <UpdateImagesDialog stack={stack} open={open} onOpenChange={setOpen} />
      ) : null}
    </>
  );
}

// UpdateStackAction is the header's Update stack ({n}) (D-06, UI-SPEC "Stack header action"): outline, with the
// CircleArrowUp, shown only while n services of a stack TierPlan manages have an update on offer. It opens the
// compact confirm for the whole stack, whose "Review everything first" opens the full review of Update images…
// (D-16). It is off, with the role it takes, for a user who may not update, and it is not there while an
// operation is under way on the stack. A stack found on the engine has no such action: its page offers
// "Adopt to update…" (D-09).
function UpdateStackAction({ stack }: StackActionsProps) {
  const t = useT();
  const own = ownStackNeeds(t, stack);
  const needs = useNeeds("services.control", stack.envId);
  const deploys = useNeeds("stacks.deploy", stack.envId);
  const envName = useEnvName(stack.envId);
  const [confirming, setConfirming] = useState(false);
  const [reviewing, setReviewing] = useState(false);
  const count = stack.update?.state === "update_available" ? stack.update.count : 0;
  if (count <= 0 || isOperating(stack.state) || stack.source === "unmanaged") return null;
  const allowed = !own && needs.allowed && deploys.allowed;
  const reason = allowed ? undefined : (own?.reason ?? needs.reason ?? deploys.reason);
  if (!allowed && !reason) return null;
  return (
    <>
      <NeedsTooltip reason={reason}>
        <Button
          type="button"
          variant="outline"
          className="max-md:h-11"
          onClick={() => setConfirming(true)}
        >
          <CircleArrowUp aria-hidden="true" />
          {t("updates.stack.action.update", { count })}
        </Button>
      </NeedsTooltip>
      {allowed && confirming ? (
        <UpdateConfirmDialog
          envId={stack.envId}
          envName={envName}
          workload={{ kind: "stack", name: stack.name }}
          onReview={() => {
            setConfirming(false);
            setReviewing(true);
          }}
          onClose={() => setConfirming(false)}
        />
      ) : null}
      {allowed && reviewing ? (
        <UpdateImagesDialog stack={stack} open onOpenChange={setReviewing} />
      ) : null}
    </>
  );
}

// StopStartAction is the Stop stack… or Start stack button the stack's state calls for, or nothing.
function StopStartAction({ stack }: StackActionsProps) {
  const t = useT();
  const role = useNeeds("stacks.deploy", stack.envId);
  const needs = ownStackNeeds(t, stack) ?? role;
  const { start, pending } = useStackStart(stack);
  const [stopping, setStopping] = useState(false);

  if (canStop(stack.state)) {
    if (!needs.allowed && !needs.reason) return null;
    return (
      <>
        <NeedsTooltip reason={needs.allowed ? undefined : needs.reason}>
          <Button
            type="button"
            variant="outline"
            className="max-md:h-11"
            onClick={needs.allowed ? () => setStopping(true) : undefined}
          >
            {t("stackStop.actions.stop")}
          </Button>
        </NeedsTooltip>
        {needs.allowed ? (
          <StopStackDialog stack={stack} open={stopping} onOpenChange={setStopping} />
        ) : null}
      </>
    );
  }
  if (canStart(stack.state)) {
    if (!needs.allowed) {
      if (!needs.reason) return null;
      return (
        <NeedsTooltip reason={needs.reason}>
          <Button type="button" variant="outline" className="max-md:h-11">
            {t("stackStop.actions.start")}
          </Button>
        </NeedsTooltip>
      );
    }
    return (
      <Tooltip>
        <TooltipTrigger asChild>
          <Button
            type="button"
            variant="outline"
            className="max-md:h-11"
            aria-disabled={pending}
            onClick={() => void start()}
          >
            {pending ? t("stackStop.actions.starting") : t("stackStop.actions.start")}
          </Button>
        </TooltipTrigger>
        <TooltipContent className="max-w-sm break-words">
          {t("stackStop.actions.startTooltip")}
        </TooltipContent>
      </Tooltip>
    );
  }
  return null;
}
