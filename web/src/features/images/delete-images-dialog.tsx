// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useEffect, useId, useRef, useState } from "react";

import { BULK_CHUNK } from "@/api/containers";
import {
  type ImageRemoveAnswer,
  type ImageRemoveError,
  type ImageRemoveResults,
  useRemoveImages,
} from "@/api/images";
import { lockOfProblem } from "@/api/operation-lock";
import type { StackLock } from "@/api/stacks";
import { AgentUpdateNotice } from "@/components/agent-update-notice";
import { matchesName, TypeToConfirm } from "@/components/type-to-confirm";
import { Alert, AlertDescription } from "@/components/ui/alert";
import {
  AlertDialog,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog";
import { Button } from "@/components/ui/button";
import { Spinner } from "@/components/ui/spinner";
import {
  type BulkReport,
  type BulkReportRow,
  noAnswerText,
} from "@/features/containers/bulk-result-dialog";
import { usePendingApi } from "@/features/containers/pending";
import { type Held, heldFull, heldNote } from "@/features/images/held-reason";
import { reasonOf, requestFailure } from "@/features/images/remove-image-dialog";
import { TargetList } from "@/features/resources/target-list";
import { useEnvName } from "@/features/resources/use-env-name";
import { OperationLockAlert } from "@/features/stacks/operation-lock-alert";
import { useT } from "@/i18n/use-t";
import {
  toastError,
  toastErrorWithAction,
  toastInfo,
  toastInfoWithAction,
  toastSuccess,
  toastSuccessWithAction,
} from "@/lib/toast";

// 44px targets under 768px (D-64), the dense 32px size from there up.
const TOUCH_HEIGHT = "h-11 md:h-8";

// A node an image is on. blocked is why the list says a bulk delete would keep this copy: it is
// listed, muted, and never sent.
export interface DeleteImageNode {
  nodeId: string;
  name: string;
  blocked?: Held;
}

// One selected row of the list: the image, by its full ID and the short one the list shows, its
// names (none for a dangling image), the nodes it is on, and the key of its row so the list can
// mark it Removing….
export interface DeleteImageTarget {
  rowKey: string;
  imageId: string;
  shortId: string;
  names: readonly string[];
  nodes: readonly DeleteImageNode[];
  // A string that differs once the removal has taken effect on the row, for the pending mark.
  fingerprint: string;
}

// One line of the dialog and of the results: one image on one node.
interface Copy {
  row: DeleteImageTarget;
  node: DeleteImageNode;
}

// What a tagged image is called where there is room for one name only.
const nameOf = (row: DeleteImageTarget) => row.names[0] ?? row.shortId;

interface Failure {
  message: string;
  agentPolicy: boolean;
}

// What the person is told about one target. A target the server skipped, and one it found in use,
// was left alone, so it is "skipped" and not an error.
function outcomeOf(r: ImageRemoveAnswer | undefined): BulkReportRow["result"] {
  if (!r) return "failed";
  if (r.unsent) return "unsent";
  if (r.refused) return r.refused.lost ? "unknown" : "failed";
  if (r.result === "done") return "done";
  if (r.result === "skipped" || r.code === "image_in_use") return "skipped";
  return "failed";
}

interface DeleteImagesDialogProps {
  envId: string;
  // The selected rows. They are deleted on one confirmation, each copy answered on its own, in
  // chunks of 25 that share one bulk ID.
  rows: readonly DeleteImageTarget[];
  // On a swarm the target list says which node each copy is on.
  swarm?: boolean;
  open: boolean;
  onClose: () => void;
  // Called when the person confirms, before anything is sent.
  onConfirm?: () => void;
  // Called when the delete went through, so the list can clear what it selected.
  onDone?: () => void;
  // Called with the report: at once when a copy that was sent is skipped or failed, and when the
  // person asks for the details of one that was not.
  onDetails?: (report: BulkReport) => void;
}

// DeleteImagesDialog is "Delete {n} images?" (D-14 to D-17): the one bulk delete of images,
// tagged and unused in one section and dangling in the other, each image listed by every name it
// has. With a tagged image among those sent the person types "delete {n} images"; dangling ones
// only take one plain confirmation. A copy the list says is held is muted with the reason and not
// sent; the server judges every copy again (scope unused) whatever is sent. While the request is
// out the dialog cannot be dismissed, and a refusal of the whole request stays inside it, with
// who holds the environment when that is why. Otherwise it closes, one toast sums up, and the
// results open by themselves when a copy that was sent was skipped or failed.
export function DeleteImagesDialog({
  envId,
  rows,
  swarm = false,
  open,
  onClose,
  onConfirm,
  onDone,
  onDetails,
}: DeleteImagesDialogProps) {
  const t = useT();
  const envName = useEnvName(envId);
  // Every bulk delete asks the server to judge each image against what may still use it (D-14),
  // dangling ones too: a stopped stack can need an image that has no tag.
  const mutation = useRemoveImages(envId, "unused");
  const pendingApi = usePendingApi();
  const [typed, setTyped] = useState("");
  const [done, setDone] = useState(0);
  const [error, setError] = useState<Failure | null>(null);
  const [lock, setLock] = useState<StackLock | null>(null);
  // A second click can land before the pending state has rendered.
  const inFlight = useRef(false);
  const pending = mutation.isPending;
  const id = useId();

  // One line per image copy, in the order of the rows; a held copy is shown, not sent.
  const copies: Copy[] = rows.flatMap((row) => row.nodes.map((node) => ({ row, node })));
  const sent = copies.filter((c) => !c.node.blocked);
  const count = sent.length;
  const tagged = sent.some((c) => c.row.names.length > 0);
  const nothing = count === 0;
  const phrase = t("images.bulk.phrase", { count });
  const blocked = pending || nothing || (tagged && !matchesName(typed, phrase));

  // What was typed confirms one dialog of one size.
  useEffect(() => {
    void open;
    void count;
    setTyped("");
  }, [open, count]);

  function reset() {
    setTyped("");
    setError(null);
    setLock(null);
  }

  // reportOf lines the answers up with the copies, in the order they were asked about. Every
  // reason for keeping one is worded here from the server's fields, never with its sentence.
  function reportOf(results: ImageRemoveResults): BulkReport {
    let at = 0;
    return {
      verb: "remove",
      title: t("images.bulk.results.title"),
      itemLabel: t("images.bulk.results.image"),
      bulkId: results.bulkId,
      lost: results.lost,
      rows: copies.map(({ row, node }): BulkReportRow => {
        const line = { name: nameOf(row), node: node.name };
        if (node.blocked) {
          return { ...line, result: "skipped", reason: heldFull(t, node.blocked, node.name) };
        }
        const r = results[at];
        at += 1;
        const result = outcomeOf(r);
        let reason = "";
        let code: string | undefined = r?.code;
        if (!r) reason = t("images.remove.errors.generic");
        else if (r.unsent) reason = t("actions.refusal.unsent");
        else if (r.refused) {
          if (result === "unknown") reason = t("images.bulk.noAnswer");
          else {
            // Worded as a single request's refusal; the agent's policy keeps its code, which
            // is what draws the agent's notice.
            const failure = requestFailure(t, r.refused);
            reason = failure.message;
            if (failure.agentPolicy) code = "agent_policy_denied";
          }
        } else if (r.locked) reason = t("images.bulk.lockedLater", { env: envName });
        else if (result === "skipped" || r.code === "name_added" || r.code === "not_found") {
          reason = heldFull(t, r, node.name);
        } else if (result === "failed") {
          reason = reasonOf(t, line.name, node.name, r).message;
        }
        // An image that stayed can have lost names on the way: said beside it.
        if (r?.namesRemoved) {
          reason = `${reason} ${t("images.bulk.namesRemoved", { count: r.namesRemoved })}`;
        }
        return { ...line, result, reason, code };
      }),
    };
  }

  // The one toast a bulk comes to. Copies with no answer are counted apart from the failed.
  function messageOf(done: number, failed: number, skipped: number, unknown: number): string {
    if (unknown > 0) {
      return [
        t("images.bulk.someDone", { done }),
        failed > 0 ? t("images.bulk.failedPart", { count: failed }) : "",
        skipped > 0 ? t("actions.toast.skipped", { count: skipped }) : "",
        t("actions.toast.noAnswer", { count: unknown }),
      ]
        .filter(Boolean)
        .join(", ");
    }
    if (failed === 0) {
      if (skipped === 0) return t("images.bulk.done", { count: done });
      if (done === 0) return t("images.bulk.allSkipped", { count: skipped });
      return t("images.bulk.skippedOnly", { done, skipped });
    }
    if (skipped > 0) return t("images.bulk.partialSkipped", { done, failed, skipped });
    if (done === 0) return t("images.bulk.allFailed", { count: failed });
    return t("images.bulk.partial", { done, failed });
  }

  function sumUp(report: BulkReport, results: ImageRemoveResults) {
    const of = (result: BulkReportRow["result"]) =>
      report.rows.filter((r) => r.result === result).length;
    const failed = of("failed");
    const skipped = of("skipped");
    const unknown = of("unknown");
    let message = report.lost
      ? noAnswerText(t, "images.bulk.noAnswer", of("unsent"))
      : messageOf(of("done"), failed, skipped, unknown);
    // With no image gone but names taken off, "nothing was deleted" would be untrue.
    const namesOnly = of("done") === 0 && results.some((r) => r.namesRemoved);
    if (namesOnly) {
      message =
        unknown > 0 ? `${message}. ${t("images.bulk.someNames")}` : t("images.bulk.namesOnly");
    }
    // No answer is neither a success nor a failure: it has the neutral toast.
    const kind = failed > 0 ? "error" : unknown > 0 ? "info" : "success";
    if (!onDetails || failed + skipped + unknown === 0) {
      ({ error: toastError, info: toastInfo, success: toastSuccess })[kind](message);
      return;
    }
    const show = () => onDetails(report);
    const withAction = {
      error: toastErrorWithAction,
      info: toastInfoWithAction,
      success: toastSuccessWithAction,
    }[kind];
    withAction(message, t("actions.toast.details"), show);
    // Something that was sent was not deleted: that has to be read, not found. A copy that was
    // never sent was said before the person confirmed.
    if (report.rows.some((r, i) => !copies[i]?.node.blocked && r.result !== "done")) show();
  }

  async function confirm() {
    if (inFlight.current || blocked) return;
    inFlight.current = true;
    onConfirm?.();
    setError(null);
    setLock(null);
    setDone(0);
    // Every row something is sent for says Removing… until the list shows it differently.
    const marks = rows
      .filter((r) => r.nodes.some((n) => !n.blocked))
      .map((r) => ({ key: r.rowKey, name: nameOf(r), fingerprint: r.fingerprint }));
    pendingApi.mark(marks, "remove");
    try {
      const results = await mutation.mutateAsync({
        targets: sent.map((c) => ({ nodeId: c.node.nodeId, imageId: c.row.imageId })),
        bulkId: crypto.randomUUID(),
        onProgress: setDone,
      });
      // A row nothing was removed from is what it was: it loses its Removing… label at once.
      // The others lose it when the list shows them differently.
      const removedFrom = new Set(
        sent.filter((_, i) => results[i]?.result === "done").map((c) => c.row.rowKey),
      );
      pendingApi.release(marks.filter((m) => !removedFrom.has(m.key)).map((m) => m.key));
      reset();
      onClose();
      onDone?.();
      sumUp(reportOf(results), results);
    } catch (e) {
      pendingApi.release(marks.map((m) => m.key));
      const err = e as ImageRemoveError;
      // The server's sentence for a lock carries a raw time: the holder is worded here.
      if (err.operationLocked) setLock(lockOfProblem((location) => err.fieldOf(location)));
      else setError(requestFailure(t, err));
    } finally {
      inFlight.current = false;
    }
  }

  function change(next: boolean) {
    if (next || pending) return;
    reset();
    onClose();
  }

  // A section is every copy of the images with names, or without; it counts the ones sent.
  const sections = [
    { key: "tagged", of: copies.filter((c) => c.row.names.length > 0) },
    { key: "dangling", of: copies.filter((c) => c.row.names.length === 0) },
  ].filter((s) => s.of.length > 0);

  return (
    <AlertDialog open={open} onOpenChange={change}>
      {/* The width needs the same variant as the component's own, or that one wins. */}
      <AlertDialogContent className="max-h-[90svh] overflow-y-auto data-[size=default]:sm:max-w-140">
        <AlertDialogHeader>
          <AlertDialogTitle>
            {nothing ? t("images.bulk.nothingTitle") : t("images.bulk.title", { count })}
          </AlertDialogTitle>
          <AlertDialogDescription asChild>
            <div className="flex flex-col gap-2">
              {nothing ? (
                <p>{t("images.bulk.nothingBody")}</p>
              ) : (
                <>
                  <p>{tagged ? t("images.bulk.bodyTagged") : t("images.bulk.body")}</p>
                  {tagged ? <p>{t("images.bulk.cantSee")}</p> : null}
                  {swarm ? <p>{t("images.bulk.perNode")}</p> : null}
                </>
              )}
            </div>
          </AlertDialogDescription>
        </AlertDialogHeader>
        {sections.map((section) => (
          <section
            key={section.key}
            aria-labelledby={`${id}-${section.key}`}
            className="flex min-w-0 flex-col gap-2"
          >
            <h3 id={`${id}-${section.key}`} className="text-sm font-semibold">
              {t(`images.bulk.sections.${section.key}`, {
                count: section.of.filter((c) => !c.node.blocked).length,
              })}
            </h3>
            <TargetList
              stacked
              short={sections.length > 1}
              swarm={swarm}
              label={t("images.bulk.column")}
              rows={section.of.map(({ row, node }) => ({
                name: row.shortId,
                names: row.names,
                node: node.name,
                skipped: Boolean(node.blocked),
                note: node.blocked ? heldNote(t, node.blocked) : undefined,
              }))}
            />
          </section>
        ))}
        {tagged ? (
          <TypeToConfirm
            name={phrase}
            value={typed}
            onChange={setTyped}
            onConfirm={() => void confirm()}
            disabled={pending}
          />
        ) : null}
        {lock ? (
          <>
            <Alert variant="destructive" role="alert">
              <AlertDescription>{t("images.bulk.lockRefused")}</AlertDescription>
            </Alert>
            <OperationLockAlert lock={lock} envId={envId} envName={envName} />
          </>
        ) : null}
        {error ? (
          error.agentPolicy ? (
            <AgentUpdateNotice envId={envId} />
          ) : (
            <Alert variant="destructive" role="alert">
              <AlertDescription className="break-words">{error.message}</AlertDescription>
            </Alert>
          )
        ) : null}
        <AlertDialogFooter>
          {/* Radix focuses the Cancel button when the dialog opens. */}
          <AlertDialogCancel disabled={pending} className={TOUCH_HEIGHT}>
            {t("images.bulk.cancel")}
          </AlertDialogCancel>
          {nothing ? null : (
            <Button
              type="button"
              aria-disabled={blocked}
              className={`${TOUCH_HEIGHT} bg-destructive-fill text-white hover:bg-destructive-fill/90 aria-disabled:cursor-not-allowed aria-disabled:opacity-50`}
              onClick={() => {
                if (!blocked) void confirm();
              }}
            >
              {pending ? (
                <>
                  <Spinner aria-hidden="true" />
                  {count > BULK_CHUNK
                    ? t("images.bulk.progress", { done, total: count })
                    : t("images.bulk.pending")}
                </>
              ) : (
                t("images.bulk.confirm", { count })
              )}
            </Button>
          )}
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  );
}
