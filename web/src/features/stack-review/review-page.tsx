// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { CircleX, Info, TriangleAlert } from "lucide-react";
import { useId, useState } from "react";
import { useRestoreStack } from "@/api/stack-drift";
import { usePullStackGit } from "@/api/stack-git";
import { useRollbackToRevision } from "@/api/stack-history";
import {
  type DeployRequestError,
  type ReviewMode,
  type ReviewRequestError,
  reviewQuery,
  type StackDeployInput,
  type StackReview,
  stackQuery,
  useDeployStack,
} from "@/api/stacks";
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { Empty, EmptyDescription, EmptyHeader, EmptyTitle } from "@/components/ui/empty";
import { Skeleton } from "@/components/ui/skeleton";
import { Spinner } from "@/components/ui/spinner";
import { Tabs, TabsContent, TabsList, TabsScroller, TabsTrigger } from "@/components/ui/tabs";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { useEnvName } from "@/features/resources/use-env-name";
import { EditorFooter } from "@/features/service-editor/editor-footer";
import { shortSha } from "@/features/stack-git/sha-link";
import { BlockingList } from "@/features/stack-review/blocking-list";
import { CommitsCard } from "@/features/stack-review/commits-card";
import { ConcurrentDeployPanel } from "@/features/stack-review/concurrent-deploy-panel";
import { ImagePinTable } from "@/features/stack-review/image-pin-table";
import { IngressSection } from "@/features/stack-review/ingress-section";
import { MovedHeadNote } from "@/features/stack-review/moved-head-note";
import { OtherResourcesTable } from "@/features/stack-review/other-resources-table";
import { RevertsDriftSection } from "@/features/stack-review/reverts-drift-section";
import { ReviewSummary } from "@/features/stack-review/review-summary";
import { ServiceDiffList } from "@/features/stack-review/service-diff-list";
import { WarningsList } from "@/features/stack-review/warnings-list";
import { YamlDiff } from "@/features/stack-review/yaml-diff";
import { type OwnStackFacts, ownStackNeeds, ownStackWords } from "@/features/stacks/own-stack";
import { pullReason } from "@/features/stacks/stack-actions";
import { thresholdText } from "@/features/vulns/vuln-badge";
import { type OverrideKey, VulnOverrideDialog } from "@/features/vulns/vuln-override-dialog";
import { usePermission } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";
import { toastError, toastInfo } from "@/lib/toast";

type Translate = (key: string, options?: Record<string, unknown>) => string;

interface ReviewPageProps {
  envId: string;
  stackId: string;
  // What is reviewed: the saved draft (deploy), a fresh digest for the named services (update), an earlier revision
  // (rollback) or the deployed revision again (restore).
  mode?: ReviewMode;
  services?: string[];
  // For a roll back, the revision it restores.
  revision?: number;
  // What to do once the server has started the deploy: the route replaces this page with the
  // deploy's console, so Back returns to the editor and not to a finished review.
  onDeployed: (jobId: string) => void;
}

// deployRefusal words a deploy the server refused. The server decides every refusal; this only
// says what it means in the page's words (T-06-60). A draft or digests that moved since the
// review are the same advice: look again.
function deployRefusal(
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
    case "draft_changed":
      return t("stackReview.deployErrors.draftChanged");
    case "pins_invalid":
      return t("stackReview.deployErrors.pinsInvalid");
    case "services_invalid":
      return t("stackUpdate.refusal.services_invalid");
    case "concurrent_unacknowledged":
      return t("stackYamlDiff.concurrent.refused");
    case "privileged_compose":
      return t("stackReview.deployErrors.needsAdmin");
    case "stack_name_clash":
      return t("stackReview.deployErrors.nameClash");
    case "target_changed":
    case "target_engine_missing":
      return t("stackReview.deployErrors.targetChanged");
    case "too_many_deploys":
      return t("stackReview.deployErrors.tooMany");
    case "ingress_refused":
      return t("stackIngress.review.refused");
  }
  if (err.status === 0) return t("stackReview.deployErrors.lost");
  if (err.status === 403) return t("stackReview.deployErrors.permission");
  return t("stackReview.deployErrors.generic");
}

// rollbackRefusal words a roll back the server refused: the answers only a roll back gives, then the ones it
// shares with a deploy.
function rollbackRefusal(
  t: Translate,
  err: DeployRequestError,
  envName: string,
  stack: OwnStackFacts | undefined,
): string {
  switch (err.type) {
    case "deployed_changed":
      return t("stackRollback.review.errors.deployedChanged");
    case "revision_not_good":
      return t("stackRollback.review.errors.notGood");
    case "revision_not_found":
      return t("stackRollback.review.errors.gone");
    case "privileged_compose":
      return t("stackRollback.review.errors.needsAdmin");
    case "stack_invalid":
    case "compose_invalid":
    case "compose_unsupported":
    case "pins_invalid":
      return t("stackRollback.review.errors.invalid");
  }
  if (err.status === 0) return t("stackRollback.review.errors.lost");
  const shared = deployRefusal(t, err, envName, stack);
  return shared === t("stackReview.deployErrors.generic")
    ? t("stackRollback.review.errors.generic")
    : shared;
}

// restoreRefusal words a restore the server refused: the answers only a restore gives, then the ones it shares with
// a deploy.
function restoreRefusal(
  t: Translate,
  err: DeployRequestError,
  envName: string,
  stack: OwnStackFacts | undefined,
): string {
  switch (err.type) {
    case "deployed_changed":
      return t("stackRestore.review.errors.deployedChanged");
    case "no_deployed_revision":
      return t("stackRestore.review.errors.none");
    case "privileged_compose":
      return t("stackRestore.review.errors.needsAdmin");
    case "stack_invalid":
    case "compose_invalid":
    case "compose_unsupported":
    case "pins_invalid":
      return t("stackRestore.review.errors.invalid");
  }
  if (err.status === 0) return t("stackRestore.review.errors.lost");
  const shared = deployRefusal(t, err, envName, stack);
  return shared === t("stackReview.deployErrors.generic")
    ? t("stackRestore.review.errors.generic")
    : shared;
}

// A refused claim says which hostname in the server's own sentence, already redacted by the server. It is drawn as
// text after the page's sentence.
function refusalDetail(err: DeployRequestError): string | undefined {
  return err.type === "ingress_refused" && err.reason ? err.reason : undefined;
}

// The review's code for the blocking problem of an environment that is busy. It has nothing in the
// files to fix, so it is shown as the operation lock and not among the errors.
const OPERATION_LOCKED = "operation_locked";

// listOf joins the kinds of host access into one phrase: "bind mounts and host networking".
function listOf(items: string[]): string {
  return new Intl.ListFormat("en", { style: "long", type: "conjunction" }).format(items);
}

type GitReview = NonNullable<StackReview["git"]>;

// The words of a source in the review of a change of source: its folder, repository and ref, and the compose files when
// they are all that differs from the source it replaces ("{old source}" of UI-SPEC "Source-change title").
function describeSource(
  t: Translate,
  s: GitReview | NonNullable<GitReview["replaces"]>,
  files: boolean,
): string {
  const source = t("stackReview.git.source", {
    folder: s.folder || t("stackGit.status.rootFolder"),
    repo: s.repoName || t("stackGit.strip.repoUnknown"),
    ref: s.refKind === "commit" ? shortSha(s.ref) : s.ref,
  });
  return files
    ? t("stackReview.git.sourceFiles", { source, files: listOf(s.composeFiles ?? []) })
    : source;
}

function sourceWords(t: Translate, now: GitReview, old: NonNullable<GitReview["replaces"]>) {
  const describe = (s: GitReview | NonNullable<GitReview["replaces"]>, files: boolean) =>
    describeSource(t, s, files);
  // Only the compose files differ: the two sources would read the same without them.
  const sameWhere =
    old.folder === now.folder &&
    old.refKind === now.refKind &&
    old.ref === now.ref &&
    old.repoName === now.repoName;
  return { now: describe(now, sameWhere), old: describe(old, sameWhere) };
}

// noChange says whether a deploy of the review would do nothing: no service to add, change or
// remove, and no network, secret or config but the external ones the stack only names.
function noChange(data: StackReview): boolean {
  return (
    (data.services ?? []).length === 0 && (data.objects ?? []).every((o) => o.change === "external")
  );
}

// deployReason is why Deploy stack is off, in the order that matters: host access the caller may
// not deploy, an image the registry cannot be asked about, errors, a stack with nothing to change,
// and a deployment made after the draft was started that the person has not acknowledged.
// Warnings are never a reason (D-10). Absent when a deploy may start. The server refuses
// every one of these again at the deploy; this only says why the button waits. A restore with nothing
// to change has no drift to put back.
function deployReason(
  t: Translate,
  data: StackReview,
  acknowledged: boolean,
  locked: boolean,
  envName: string,
  restore: boolean,
): string | undefined {
  // Another operation holds the environment: nothing can start until it ends, whatever else is true.
  if (locked) return t("stackConverge.lock.reason", { env: envName });
  const kinds = data.needsAdmin ?? [];
  if (kinds.length > 0) return t("stackReview.reasons.needsAdmin", { kinds: listOf(kinds) });
  const lost = (data.images ?? []).find(
    (i) => i.state === "unreachable" || i.state === "unresolved",
  );
  if (lost) return t("stackReview.reasons.lookup", { ref: lost.image });
  const errors = (data.problems ?? []).filter(
    (p) => p.severity === "error" && p.code !== OPERATION_LOCKED,
  ).length;
  if (errors > 0) return t("stackReview.reasons.errors", { count: errors });
  if (noChange(data)) {
    return t(restore ? "stackRestore.review.reasons.nothing" : "stackReview.reasons.nothing");
  }
  // A deployment made since the draft was started needs the person to say they saw it (D-09).
  if (data.concurrent && !acknowledged) return t("stackYamlDiff.concurrent.reason");
  return undefined;
}

// overrideKeysOf lists what a reason covers: each content key of the images the stored verdict would block and
// of the incoming ones that could not be scanned, so the person sees every key the override names (T-35-44).
function overrideKeysOf(
  t: Translate,
  blocked: StackReview["images"],
  unscannable: StackReview["images"],
  threshold: number | undefined,
): OverrideKey[] {
  const out = new Map<string, OverrideKey>();
  for (const row of blocked ?? []) {
    for (const key of row.vuln?.keys ?? []) {
      out.set(key, {
        key,
        image: row.image,
        breakdown: t("vulnsGate.review.blockCount", {
          count: row.vuln?.verdict?.block ?? 0,
          threshold: thresholdText(t, threshold),
        }),
      });
    }
  }
  for (const row of unscannable ?? []) {
    for (const key of row.vuln?.keys ?? []) {
      if (!out.has(key))
        out.set(key, { key, image: row.image, reason: row.vuln?.badge.reason || "unknown" });
    }
  }
  return [...out.values()];
}

// loadRefusal words a review the server would not make.
function loadRefusal(t: Translate, err: Error | null): string {
  const type = (err as ReviewRequestError | null)?.type;
  if (type === "target_changed" || type === "target_engine_missing") {
    return t("stackReview.error.targetChanged");
  }
  if (type === "services_invalid") return t("stackUpdate.refusal.services_invalid");
  if (type === "no_deployed_revision") return t("stackRestore.review.error.none");
  if (type === "revision_not_good") return t("stackRollback.review.error.notGood");
  if (type === "revision_not_found") return t("stackRollback.review.error.gone");
  return t("stackReview.error.body");
}

// ReviewPage is the second step of a deploy (STK-06, D-08, D-10, D-11): what the deploy would
// change against what is running, field by field, and the images it would run. Nothing deploys
// that the person did not see: Deploy stack sends the version of the draft and the digests this
// page was made of, and the server refuses a draft that moved since. The page is capped at
// 1152px; every value is text.
export function ReviewPage({
  envId,
  stackId,
  mode = "deploy",
  services = [],
  revision,
  onDeployed,
}: ReviewPageProps) {
  const t = useT();
  const envName = useEnvName(envId);
  const stack = useQuery(stackQuery(envId, stackId));
  const review = useQuery(reviewQuery(envId, stackId, mode, services, revision));
  const deploy$ = useDeployStack(envId, stackId);
  const rollback$ = useRollbackToRevision(envId, stackId);
  const restore$ = useRestoreStack(envId, stackId);
  const [deployError, setDeployError] = useState<string | null>(null);
  // The server's reason for a refused hostname claim, shown after the sentence.
  const [refusalReason, setRefusalReason] = useState<string | undefined>(undefined);
  const [tab, setTab] = useState<string | null>(null);
  const [acknowledged, setAcknowledged] = useState(false);
  // The roll back was refused because the stack was deployed again: the review is out of date and says so.
  const [stale, setStale] = useState(false);
  // The override dialog of "Deploy anyway…".
  const [overriding, setOverriding] = useState(false);
  const mayOverride = usePermission("vulns.override", envId);
  const name = stack.data?.name;
  const data = review.data;
  const update = mode === "update";
  const rollback = mode === "rollback" && revision !== undefined;
  const restore = mode === "restore";
  // A roll back and a restore are both the exact redeploy of a stored revision: its digests, no registry. The revision a
  // restore redeploys is the deployed one, which the review names.
  const exact = rollback || restore;
  const seq = restore ? data?.revision : revision;
  // The review of the draft of a git stack says which commit it deploys (D-17). The title waits for nothing: the stack
  // knows it is from git; the body and the commit line wait for the review, which names the commit.
  const gitStack = mode === "deploy" && !!stack.data?.git;
  const gitReview = mode === "deploy" ? data?.git : undefined;
  const pull$ = usePullStackGit(envId, stackId);
  // The commit the ref points at now, when it is not the one reviewed (D-17). A review is never read again by itself, so
  // it knows the head as it was when it was made; the stack's page is read again every 30 seconds and may know a newer
  // one. Either moving away from the reviewed commit is worth saying, and a person who presses Review gets the truth
  // from a new pull. A fixed commit does not move.
  const stackHead = stack.data?.git?.headSha ?? "";
  const reviewedHead = gitReview?.headCommit ?? "";
  // A draft that holds a new source (D-11) is about that source: the stack's head belongs to the source it replaces.
  const replaces = gitReview?.replaces;
  // A draft that points an inline or adopted stack at a repository (D-24) is the first sync with it: the same.
  const converts = gitReview?.converts === true;
  const movedOn =
    gitReview && !replaces && !converts && gitReview.refKind !== "commit"
      ? [stackHead, reviewedHead].find((h) => h !== "" && h !== gitReview.commit) || ""
      : "";

  // Review the new commit: pull it into the draft again, then read the review again. The draft version, the pins and
  // the commit line all come from the new review; a failed pull changes nothing and the old review stands.
  async function reviewMovedHead() {
    if (pull$.isPending) return;
    try {
      await pull$.mutateAsync();
    } catch (e) {
      const ref = gitReview?.ref ?? "";
      toastError(t("stackGit.pull.failed", { ref, reason: pullReason(t, e, ref) }));
      return;
    }
    void review.refetch();
  }

  // Roll back stack sends the revision that was reviewed and the deployed revision the review was made against,
  // so the server refuses a stack that was deployed again since. Like a deploy, it is pending after the first
  // click and the request is never repeated.
  function rollBack() {
    if (!data || revision === undefined || rollback$.isPending || rollback$.isSuccess) return;
    setDeployError(null);
    setRefusalReason(undefined);
    rollback$.mutate(
      { revision, ...(data.deployedSeq > 0 ? { expectedDeployed: data.deployedSeq } : {}) },
      {
        onSuccess: (answer) => onDeployed(answer.jobId),
        onError: (err) => {
          setDeployError(rollbackRefusal(t, err, envName, stack.data));
          setRefusalReason(refusalDetail(err));
          setStale(err.type === "deployed_changed");
        },
      },
    );
  }

  // Restore stack sends the deployed revision that was reviewed, and the server refuses it when the stack was deployed
  // again since. Like a deploy, it is pending after the first click and the request is never repeated: a restore only
  // ever starts from this click (D-23).
  function restoreStack() {
    if (!data || seq === undefined || restore$.isPending || restore$.isSuccess) return;
    setDeployError(null);
    setRefusalReason(undefined);
    restore$.mutate(
      { revision: seq },
      {
        onSuccess: (answer) => onDeployed(answer.jobId),
        onError: (err) => {
          setDeployError(restoreRefusal(t, err, envName, stack.data));
          setRefusalReason(refusalDetail(err));
          setStale(err.type === "deployed_changed");
        },
      },
    );
  }

  // Deploy sends what was reviewed and nothing else. The button is pending after the first click
  // and the request is never repeated (T-07-73).
  function deployBody(): StackDeployInput | undefined {
    if (!data) return undefined;
    return {
      draftVersion: data.draftVersion,
      pins: data.pins,
      mode: update ? "update" : "deploy",
      ...(update ? { services } : {}),
      // Sent only when the review said a deployment was made since, and the box was ticked.
      ...(data.concurrent && acknowledged ? { acknowledgeConcurrent: true } : {}),
    };
  }

  // Deploy anyway sends the same body with the reason and the keys the dialog listed. A refusal stays in the
  // dialog, which words it and keeps the reason; success opens the console like any deploy.
  async function deployAnyway(reason: string, keys: string[]) {
    const body = deployBody();
    // Nothing is sent here, so the dialog must not close as if it had been: it stays open with the generic
    // start failure and the reason kept.
    if (!body || deploy$.isPending || deploy$.isSuccess) throw new Error("deploy_not_started");
    const answer = await deploy$.mutateAsync({ ...body, vulnOverride: { reason, keys } });
    onDeployed(answer.jobId);
  }

  function deploy() {
    const body = deployBody();
    if (!body || deploy$.isPending || deploy$.isSuccess) return;
    setDeployError(null);
    setRefusalReason(undefined);
    deploy$.mutate(body, {
      onSuccess: (answer) => onDeployed(answer.jobId),
      onError: (err) => {
        setDeployError(deployRefusal(t, err, envName, stack.data));
        setRefusalReason(refusalDetail(err));
      },
    });
  }

  // The lock shows in the stack's own answer and in the review's problems; either holds Deploy back.
  const locked =
    Boolean(stack.data?.lock) || (data?.problems ?? []).some((p) => p.code === OPERATION_LOCKED);
  // The stack TierPlan runs in is compared like any other and never deployed from here (D-55): that stands before
  // every other reason, since nothing on this page can lift it.
  const own = ownStackNeeds(t, stack.data);
  const reason =
    own?.reason ??
    (data ? deployReason(t, data, acknowledged, locked, envName, restore) : undefined);
  const blocked = !data || reason !== undefined;
  const starting = restore
    ? restore$.isPending || restore$.isSuccess
    : rollback
      ? rollback$.isPending || rollback$.isSuccess
      : deploy$.isPending || deploy$.isSuccess;
  const reasonId = useId();
  // The stored verdict is advisory (D-25): it warns, and offers the override, and never holds Deploy back.
  const gate = data?.gate;
  const gateOn = gate?.blocking === true && (mode === "deploy" || update);
  const images = data?.images ?? [];
  const wouldBlock = gateOn ? images.filter((i) => i.vuln?.wouldBlock) : [];
  const unscannable = gateOn ? images.filter((i) => i.vuln?.state === "unscannable") : [];
  const overrideKeys = overrideKeysOf(t, wouldBlock, unscannable, gate?.threshold);
  // Deploy anyway is offered only to someone who may use it, and never in place of a Deploy held back for
  // another reason: that keeps its label, its tooltip and aria-disabled.
  const anyway =
    wouldBlock.length > 0 &&
    gate?.overrideAllowed === true &&
    mayOverride &&
    overrideKeys.length > 0 &&
    !blocked;
  // How the summary Alert ends: what this person can do about it. On the own stack nobody can deploy anyway.
  const overrideSentence = own
    ? ""
    : gate?.overrideAllowed !== true
      ? t("vulnsGate.review.overridesOff", { environment: envName })
      : !mayOverride
        ? t("vulnsGate.review.askPermission", { permission: t("grants.extra.vulnsOverride.label") })
        : t(update ? "vulnsGate.review.canOverrideUpdate" : "vulnsGate.review.canOverride");
  const problems = (data?.problems ?? []).filter((p) => p.code !== OPERATION_LOCKED);
  const changed = data?.services ?? [];
  const unchanged = data !== undefined && noChange(data);
  const yaml = data?.yaml;
  const yamlChanged = yaml?.changedLines ?? 0;
  // Changes (against what is running) is the page's first tab, unless there is nothing to show
  // there and the text still differs from the last deploy.
  const shown = tab ?? (unchanged && yamlChanged > 0 ? "yaml" : "changes");
  const firstDeploy = !exact && changed.length > 0 && changed.every((s) => s.change === "added");
  const failed = review.isError && !data;
  // A standalone host recreates containers; a swarm, services (the group and the warning word it).
  const ownershipContext: { context?: "standalone" } =
    stack.data?.target === "standalone" ? { context: "standalone" } : {};

  // Pressing Deploy stack while it is off says why, for a touch screen that has no hover.
  function pressed() {
    if (reason) toastInfo(reason);
  }

  const deployButton = (
    <Button
      type="button"
      className="max-md:h-11 aria-disabled:cursor-not-allowed aria-disabled:opacity-50"
      aria-disabled={blocked || starting ? true : undefined}
      aria-describedby={reason ? reasonId : undefined}
      onClick={
        blocked || starting
          ? pressed
          : anyway
            ? () => setOverriding(true)
            : restore
              ? restoreStack
              : rollback
                ? rollBack
                : deploy
      }
    >
      {starting ? (
        <>
          <Spinner aria-hidden="true" />
          {t(
            restore
              ? "stackRestore.review.footer.starting"
              : rollback
                ? "stackRollback.review.footer.starting"
                : "stackReview.footer.starting",
          )}
        </>
      ) : anyway ? (
        t(update ? "vulnsGate.review.updateAnyway" : "vulnsGate.review.deployAnyway")
      ) : (
        t(
          restore
            ? "stackRestore.review.footer.restore"
            : rollback
              ? "stackRollback.review.footer.rollback"
              : "stackReview.footer.deploy",
        )
      )}
    </Button>
  );

  return (
    <div className="mx-auto flex w-full max-w-6xl flex-col gap-6">
      <div className="flex flex-col gap-1">
        {name === undefined ? (
          <Skeleton className="h-7 w-64" />
        ) : (
          <h3 className="text-xl font-semibold break-all">
            {restore
              ? t("stackRestore.review.title", { name })
              : rollback
                ? t("stackRollback.review.title", { name, seq: revision })
                : update
                  ? t("stackReview.titleUpdate", { name })
                  : replaces || converts
                    ? t("stackReview.titleSource", { name })
                    : gitStack
                      ? t("stackReview.titleGit", { name })
                      : t("stackReview.title", { name })}
          </h3>
        )}
        {/* The environment's name has no place to break it in where its owner gave it none. */}
        <p className="text-sm wrap-anywhere text-muted-foreground">
          {restore
            ? seq === undefined
              ? t("stackRestore.review.bodyPending")
              : t("stackRestore.review.body", { seq })
            : rollback
              ? t("stackRollback.review.body", { seq: revision })
              : update
                ? t("stackReview.bodyUpdate")
                : gitReview && replaces
                  ? t("stackReview.bodySource", sourceWords(t, gitReview, replaces))
                  : gitReview && converts
                    ? t("stackReview.bodyConvert", { now: describeSource(t, gitReview, false) })
                    : gitReview
                      ? t("stackReview.bodyGit", {
                          ref:
                            gitReview.refKind === "commit"
                              ? shortSha(gitReview.ref)
                              : gitReview.ref,
                          folder: gitReview.folder || t("stackGit.status.rootFolder"),
                          sha: shortSha(gitReview.commit),
                          env: envName,
                        })
                      : t("stackReview.body", { env: envName })}
        </p>
        {data || failed ? null : (
          <p role="status" className="text-sm text-muted-foreground">
            {t("stackReview.loading")}
          </p>
        )}
      </div>
      {failed ? (
        <Alert variant="destructive">
          <CircleX aria-hidden="true" />
          <AlertDescription className="flex flex-wrap items-center gap-3">
            <span>{t("stackReview.error.title")}</span>
            <span>{loadRefusal(t, review.error)}</span>
            <Button
              type="button"
              variant="outline"
              size="sm"
              className="max-md:h-11"
              disabled={review.isFetching}
              onClick={() => void review.refetch()}
            >
              {t("stackReview.error.retry")}
            </Button>
          </AlertDescription>
        </Alert>
      ) : (
        <>
          {gitReview && movedOn ? (
            <MovedHeadNote
              refName={gitReview.ref}
              reviewed={gitReview.commit}
              latest={movedOn}
              onReview={() => void reviewMovedHead()}
              pending={pull$.isPending || review.isFetching}
            />
          ) : null}
          {data?.concurrent ? (
            <ConcurrentDeployPanel
              concurrent={data.concurrent}
              acknowledged={acknowledged}
              onAcknowledge={setAcknowledged}
            />
          ) : null}
          {rollback && stack.data?.draftSavedAt ? (
            <Alert role="status">
              <Info aria-hidden="true" />
              <AlertDescription>{t("stackRollback.review.draftNotice")}</AlertDescription>
            </Alert>
          ) : null}
          {rollback && stack.data?.git?.autoDeploy ? (
            <Alert role="status" data-slot="rollback-pauses-auto-deploy">
              <Info aria-hidden="true" />
              <AlertDescription>{t("stackReview.git.rollbackNote")}</AlertDescription>
            </Alert>
          ) : null}
          <BlockingList problems={problems} envId={envId} stackId={stackId} />
          <WarningsList problems={problems} envId={envId} stackId={stackId} />
          {firstDeploy ? (
            <Alert role="status">
              <Info aria-hidden="true" />
              <AlertTitle>{t("stackReview.firstDeploy.title")}</AlertTitle>
              <AlertDescription>{t("stackReview.firstDeploy.body")}</AlertDescription>
            </Alert>
          ) : null}
          {data?.adoption?.pending && data.summary.ownershipOnly > 0 ? (
            <Alert role="status">
              <Info aria-hidden="true" />
              <AlertTitle>
                {t("stackOwnership.restart.title", {
                  count: data.summary.ownershipOnly,
                  ...ownershipContext,
                })}
              </AlertTitle>
              <AlertDescription>
                {t("stackOwnership.restart.body", ownershipContext)}
              </AlertDescription>
            </Alert>
          ) : null}
          {data && !restore ? (
            <RevertsDriftSection
              reverts={data.revertsDrift ?? []}
              unavailable={data.revertsDriftUnavailable}
              mode={rollback ? "rollback" : update ? "update" : "deploy"}
            />
          ) : null}
          <ReviewSummary summary={data?.summary} git={gitReview} />
          {gitReview && gitReview.deployedCommit !== "" && !gitReview.sourceChanged ? (
            <CommitsCard
              envId={envId}
              stackId={stackId}
              head={gitReview.commit}
              folder={gitReview.folder}
              repoHost={stack.data?.git?.repoHost ?? ""}
              repoPath={stack.data?.git?.repoPath ?? ""}
            />
          ) : null}
          {wouldBlock.length > 0 && gate ? (
            <Alert variant="warning" role="status" data-testid="would-block-alert">
              <TriangleAlert aria-hidden="true" />
              <AlertTitle>
                {t("vulnsGate.review.blockedTitle", { count: wouldBlock.length })}
              </AlertTitle>
              <AlertDescription>
                {t("vulnsGate.review.blockedBody", { threshold: thresholdText(t, gate.threshold) })}{" "}
                {overrideSentence}
              </AlertDescription>
            </Alert>
          ) : null}
          <ImagePinTable
            images={data ? (data.images ?? []) : undefined}
            gate={gate}
            mode={mode}
            revision={seq}
            git={!!gitReview}
            envId={envId}
          />
          {unchanged ? (
            <Empty className="border">
              <EmptyHeader>
                <EmptyTitle role="heading" aria-level={3}>
                  {t("stackReview.noChanges.title")}
                </EmptyTitle>
                <EmptyDescription>
                  {restore
                    ? t("stackRestore.review.noChanges.body", { seq })
                    : rollback
                      ? t("stackRollback.review.noChanges.body", { seq: revision })
                      : update
                        ? t("stackReview.noChanges.bodyUpdate")
                        : t("stackReview.noChanges.body")}
                </EmptyDescription>
              </EmptyHeader>
            </Empty>
          ) : null}
          {data && (!unchanged || yamlChanged > 0) ? (
            <Tabs value={shown} onValueChange={setTab} className="gap-4">
              <TabsScroller>
                <TabsList
                  variant="line"
                  aria-label={t("stackReview.changes.label")}
                  className="h-9"
                >
                  <TabsTrigger value="changes" className="max-md:h-11">
                    {t("stackReview.changes.tab")}
                  </TabsTrigger>
                  <TabsTrigger value="yaml" className="max-md:h-11">
                    {yamlChanged > 0
                      ? t("stackYamlDiff.tabCount", { count: yamlChanged })
                      : t("stackYamlDiff.tab")}
                  </TabsTrigger>
                </TabsList>
              </TabsScroller>
              <TabsContent value="changes" className="flex flex-col gap-4">
                <ServiceDiffList services={changed} context={ownershipContext.context} />
                <IngressSection ingress={data.ingress} target={stack.data?.target} />
                <OtherResourcesTable objects={data.objects ?? []} />
              </TabsContent>
              <TabsContent value="yaml">
                <YamlDiff
                  hunks={yaml?.hunks}
                  lines={yaml?.lines}
                  caption={
                    restore
                      ? t("stackRestore.review.yamlCaption", { seq })
                      : rollback
                        ? t("stackRollback.review.yamlCaption", {
                            seq: revision,
                            deployed: data.deployedSeq,
                          })
                        : t("stackYamlDiff.caption")
                  }
                />
              </TabsContent>
            </Tabs>
          ) : null}
        </>
      )}
      {deployError ? (
        <Alert variant="destructive">
          <CircleX aria-hidden="true" />
          <AlertDescription className="flex flex-wrap items-center gap-3 break-words">
            <span>{deployError}</span>
            {refusalReason ? <span>{refusalReason}</span> : null}
            {stale ? (
              <Button
                type="button"
                variant="outline"
                size="sm"
                className="max-md:h-11"
                disabled={review.isFetching}
                onClick={() => {
                  setDeployError(null);
                  setRefusalReason(undefined);
                  setStale(false);
                  void review.refetch();
                }}
              >
                {t(
                  restore
                    ? "stackRestore.review.errors.reviewAgain"
                    : "stackRollback.review.errors.reviewAgain",
                )}
              </Button>
            ) : null}
          </AlertDescription>
        </Alert>
      ) : null}
      <EditorFooter>
        {reason ? (
          <p id={reasonId} className="me-auto min-w-0 text-sm break-words text-muted-foreground">
            {reason}
          </p>
        ) : null}
        <Button asChild variant="outline" className="max-md:h-11">
          {restore ? (
            <Link to="/env/$envId/stacks/$stackId/drift" params={{ envId, stackId }}>
              {t("stackRestore.review.footer.back")}
            </Link>
          ) : rollback ? (
            <Link
              to="/env/$envId/stacks/$stackId/history"
              params={{ envId, stackId }}
              search={{ rev: revision }}
            >
              {t("stackRollback.review.footer.back")}
            </Link>
          ) : (
            <Link to="/env/$envId/stacks/$stackId/editor" params={{ envId, stackId }}>
              {t("stackReview.footer.back")}
            </Link>
          )}
        </Button>
        {reason ? (
          <Tooltip>
            <TooltipTrigger asChild>{deployButton}</TooltipTrigger>
            <TooltipContent>{reason}</TooltipContent>
          </Tooltip>
        ) : (
          deployButton
        )}
      </EditorFooter>
      <VulnOverrideDialog
        open={overriding}
        onOpenChange={setOverriding}
        kind={update ? "update" : "deploy"}
        envName={envName}
        threshold={gate?.threshold}
        keys={overrideKeys}
        onConfirm={deployAnyway}
      />
    </div>
  );
}
