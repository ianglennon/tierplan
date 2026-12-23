// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { Link } from "@tanstack/react-router";

import { AgentUpdateNotice } from "@/components/agent-update-notice";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import type { PendingVerb } from "@/features/containers/pending";
import { TruncatedText } from "@/features/resources/resource-table";
import { useCanReadAudit } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";
import { cn } from "@/lib/utils";

// One container's part of a bulk: what happened to it and, when it did not
// work, why in the words of the UI (never a code).
export interface BulkReportRow {
  name: string;
  node: string;
  // "unknown" got no answer: it may have been done, so it is neither done nor failed. "unsent"
  // never went out, because the first request got no answer.
  result: "done" | "failed" | "skipped" | "unknown" | "unsent";
  reason: string;
  // The code behind a failure, kept so the dialog can tell an agent that needs an
  // update from the rest.
  code?: string;
}

export interface BulkReport {
  // What the bulk did. A bulk that is not about containers (a scale) names its dialog with
  // title and so needs no verb of the containers' words.
  verb: PendingVerb | "scale";
  // The words of a bulk that is not about containers: the dialog's title, and the
  // header of the first column ("Volume"). Without them the dialog reads "{Verb}
  // results" over a Container column.
  title?: string;
  itemLabel?: string;
  // The words of the Result column when a bulk's outcomes are not "Done", "Failed" and "Skipped":
  // deleting orphaned networks says "Deleted", "Failed" and "Kept".
  resultLabels?: Partial<Record<BulkReportRow["result"], string>>;
  // The ID the audit rows of this operation share (D-14), when the server made
  // one; it is what the link to the audit log filters by.
  bulkId?: string | undefined;
  // The first request got no answer, so nothing is known to have been done: the toast says that
  // instead of counting.
  lost?: true | undefined;
  rows: BulkReportRow[];
}

// noAnswerText is the toast of a bulk whose first request got no answer: the sentence its rows
// carry, and how many were never sent.
export function noAnswerText(
  t: (key: string, options?: Record<string, unknown>) => string,
  key: string,
  unsent: number,
): string {
  return [t(key), unsent > 0 ? t("actions.toast.unsent", { count: unsent }) : ""]
    .filter(Boolean)
    .join(" ");
}

// The words of the table's headers, when a bulk is not about containers. target is the first
// column ("Service"); node is the second, or null for a bulk whose rows have no node, which
// leaves the column out.
export interface BulkResultLabels {
  target?: string;
  node?: string | null;
}

interface BulkResultDialogProps {
  envId: string;
  // Open while there is a report.
  report: BulkReport | null;
  labels?: BulkResultLabels | undefined;
  // Under 768px a row is one column: the name, "{node} · {result}" and the reason.
  stacked?: boolean | undefined;
  onClose: () => void;
}

// BulkResultDialog is "Stop results": a table of Container, Node, Result and
// Reason for a bulk that partly failed, opened from the toast's Details. Names
// and reasons are text only; the table is keyboard navigable by being a table.
export function BulkResultDialog({
  envId,
  report,
  labels,
  stacked = false,
  onClose,
}: BulkResultDialogProps) {
  const t = useT();
  const canReadAudit = useCanReadAudit();
  const missing = t("dashboard.time.missing");
  const showNode = labels?.node !== null;
  const columns = (["container", "node", "result", "reason"] as const).filter(
    (c) => c !== "node" || showNode,
  );
  const title =
    report?.title ??
    t("actions.results.title", {
      verb: report ? t(`actions.results.verb.${report.verb}`) : "",
    });
  const agentOld = report?.rows.some((r) => r.code === "agent_policy_denied") ?? false;
  // What every column but the first takes when the dialog is stacked.
  const column = stacked && "max-md:hidden";
  // The first cell breaks a name anywhere, which the sentences under it must not inherit.
  const under = "mt-0.5 block font-sans [word-break:normal] wrap-anywhere md:hidden";
  return (
    <Dialog open={report !== null} onOpenChange={(open) => !open && onClose()}>
      <DialogContent showCloseButton={false} className="max-h-[90svh] overflow-y-auto sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>{title}</DialogTitle>
          <DialogDescription className="sr-only">{title}</DialogDescription>
        </DialogHeader>
        {agentOld ? <AgentUpdateNotice envId={envId} /> : null}
        <div className="max-h-[60svh] overflow-auto rounded-lg ring-1 ring-foreground/10">
          <table className="w-full text-sm">
            <thead className="sticky top-0 bg-muted text-xs text-muted-foreground">
              <tr>
                {columns.map((c, i) => (
                  <th
                    key={c}
                    scope="col"
                    className={cn("px-2 py-1 text-start font-semibold", i > 0 && column)}
                  >
                    {c === "container"
                      ? (labels?.target ?? report?.itemLabel ?? t("actions.results.container"))
                      : c === "node" && labels?.node
                        ? labels.node
                        : t(`actions.results.${c}`)}
                  </th>
                ))}
              </tr>
            </thead>
            <tbody>
              {(report?.rows ?? []).map((r, i) => {
                const result = report?.resultLabels?.[r.result] ?? t(`actions.results.${r.result}`);
                const failed = r.result === "failed" && "text-destructive";
                return (
                  <tr
                    // The same name can be on two nodes.
                    // biome-ignore lint/suspicious/noArrayIndexKey: a static list with no identity beyond its place
                    key={i}
                    className={cn(
                      "border-t align-top",
                      r.result === "skipped" && "text-muted-foreground",
                    )}
                  >
                    <td className="px-2 py-1 font-mono text-xs break-all">
                      {stacked && r.name.includes("@sha256:") ? (
                        <TruncatedText mono className="max-w-56">
                          {r.name}
                        </TruncatedText>
                      ) : (
                        r.name
                      )}
                      {stacked ? (
                        <>
                          <span className={cn(under, failed)}>
                            {showNode && r.node
                              ? t("actions.results.nodeResult", { node: r.node, result })
                              : result}
                          </span>
                          {r.reason ? <span className={under}>{r.reason}</span> : null}
                        </>
                      ) : null}
                    </td>
                    {showNode ? (
                      <td className={cn("px-2 py-1 break-words", column)}>{r.node}</td>
                    ) : null}
                    <td className={cn("px-2 py-1 whitespace-nowrap", failed, column)}>{result}</td>
                    <td className={cn("px-2 py-1 break-words", column)}>{r.reason || missing}</td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
        <DialogFooter>
          {report?.bulkId && canReadAudit ? (
            <Button asChild variant="outline" className="max-md:h-11">
              <Link to="/audit" search={{ bulk: report.bulkId }} onClick={onClose}>
                {t("actions.results.audit")}
              </Link>
            </Button>
          ) : null}
          <Button type="button" className="max-md:h-11" onClick={onClose}>
            {t("actions.results.close")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
