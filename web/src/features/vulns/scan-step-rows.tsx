// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { Check, CircleX, Clock, Minus } from "lucide-react";

import type { StackJobItem } from "@/api/stacks";
import { Spinner } from "@/components/ui/spinner";
import { useEnvName } from "@/features/resources/use-env-name";
import { useT } from "@/i18n/use-t";

// The scan step of a deploy and the sub-rows under it (GATE-01, D-09, UI-SPEC S1). Everything here is
// the server's word made readable: the step's skip reason, the phase of each image and platform, the
// node it runs on. The component draws props and fetches nothing of its own; it counts no finding,
// compares no score and decides no outcome.

type Translate = (key: string, options?: Record<string, unknown>) => string;

// The ID of the scan step, and of a sub-row: scan:<image> or scan:<image>|<platform>.
export const SCAN_STEP = "scan";

// The skip the server records when the gate is not wired in: the step is not drawn at all.
export const SKIP_GATE_OFF = "gate_off";

// scanSkipSentence is the sentence for why a scan step had no work, or undefined for a code this build
// has no words for (and for gate_off, which is drawn as nothing). A skip is never worded as a clean
// result.
export function scanSkipSentence(
  t: Translate,
  skip: string | undefined,
  environment: string,
): string | undefined {
  switch (skip) {
    case "no_image_changes":
    case "rollback":
    case "system":
    case "agent_needed":
      return t(`vulnsGate.skip.${skip}`);
    case "scanning_off":
      return t("vulnsGate.skip.scanning_off", { environment });
    default:
      return undefined;
  }
}

// ScanSkip is the sentence of a scan step that ended with a skip. It reads the environment's name for
// the one skip that names it.
function ScanSkip({ skip, envId }: { skip: string; envId: string }) {
  const t = useT();
  const environment = useEnvName(envId);
  const sentence = scanSkipSentence(t, skip, environment);
  if (!sentence) return null;
  return <p className="ms-6 text-xs text-muted-foreground break-words">{sentence}</p>;
}

// Mark is the mark of one sub-row, by the phase the server reports.
function Mark({ phase }: { phase: string }) {
  switch (phase) {
    case "queued":
      return <Clock aria-hidden="true" className="size-4 text-muted-foreground" />;
    case "pulling":
    case "scanning":
      return <Spinner aria-hidden="true" />;
    case "done":
      return <Check aria-hidden="true" className="size-4 text-status-online-text" />;
    case "failed":
      return <CircleX aria-hidden="true" className="size-4 text-destructive" />;
    default:
      return <Minus aria-hidden="true" className="size-4 text-muted-foreground" />;
  }
}

// phaseOf is the phase of a sub-row: the server's own word, or the one its state implies.
function phaseOf(row: StackJobItem): string {
  const phase = row.result?.phase;
  if (phase) return phase;
  return row.state === "done" ? "done" : "waiting";
}

// imageOf is the image reference a sub-row is for: the server's field, or the id past the prefix.
function imageOf(row: StackJobItem): string {
  return row.result?.image || row.id.slice(`${SCAN_STEP}:`.length).split("|")[0] || row.label;
}

function SubRow({ row }: { row: StackJobItem }) {
  const t = useT();
  const phase = phaseOf(row);
  return (
    <li className="flex flex-col gap-1 py-1">
      <span className="flex items-start gap-2">
        <span className="mt-0.5 shrink-0">
          <Mark phase={phase} />
        </span>
        <span className="min-w-0 font-mono text-sm break-all">{imageOf(row)}</span>
      </span>
      <span className="ms-6 text-xs text-muted-foreground break-words">
        {phase === "waiting" ? t("vulnsGate.step.waiting") : t(`stackDeploy.state.${row.state}`)}
      </span>
    </li>
  );
}

interface ScanStepRowsProps {
  // The scan step itself, and the sub-rows under it.
  step: StackJobItem;
  rows: readonly StackJobItem[];
  envId: string;
}

// ScanStepRows is what sits under the scan step's line: the reason it had no work, or one sub-row for each
// image and platform the gate is judging.
export function ScanStepRows({ step, rows, envId }: ScanStepRowsProps) {
  const t = useT();
  const skip = step.result?.skip;
  if (skip) return <ScanSkip skip={skip} envId={envId} />;
  if (rows.length === 0) return null;
  return (
    <ul aria-label={t("vulnsGate.step.rowsLabel")} className="ms-6 flex flex-col">
      {rows.map((row) => (
        <SubRow key={row.id} row={row} />
      ))}
    </ul>
  );
}
