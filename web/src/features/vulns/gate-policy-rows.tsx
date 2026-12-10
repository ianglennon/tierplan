// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { Info } from "lucide-react";
import type { ReactNode } from "react";

import { NeedsTooltip } from "@/components/needs-tooltip";
import { Switch } from "@/components/ui/switch";
import { PolicyRow, rowIds } from "@/features/janitor/policy-row";
import { thresholdText } from "@/features/vulns/vuln-badge";
import { useT } from "@/i18n/use-t";
import { cn } from "@/lib/utils";

// One of the two gate switches as the card holds it.
export interface GateSwitch {
  checked: boolean;
  onChange: (on: boolean) => void;
  // Why the person may not change it (NeedsTooltip); absent when they may.
  locked?: string;
  // Where the value comes from, with "Use global" (the environment card); absent on the global card.
  origin?: ReactNode;
}

interface GatePolicyRowsProps {
  // The id the rows' parts are named from.
  id: string;
  // Block at as the card shows it now (saved or drafted), or null while the score typed is not one
  // the server would take.
  threshold: number | null;
  // True while scanning is off where these rows apply (the environment's draft). Blocking needs a
  // scan, so the block switch can't be turned on then; a stored On stays shown, paused, and can still
  // be switched off. The global card passes false: its switches stay editable whatever the default
  // scanning is.
  scanningOff?: boolean;
  block: GateSwitch & {
    // What the server refused a save for (blocking turned on where it cannot run), drawn under the
    // switch and named by its aria-describedby.
    error?: string;
  };
  override: GateSwitch;
}

// GatePolicyRows are the two switch rows of the scanning settings (D-01, S6): "Block vulnerable
// images" and, as its dependent row below it, "Allow overrides". The environment card and the global
// defaults card both draw them, so the words and the states are the same; each card supplies the
// values, the locks and what a change does. "Allow overrides" is never held by blocking being off:
// its helper says it only matters while blocking is on.
export function GatePolicyRows({
  id,
  threshold,
  scanningOff = false,
  block,
  override,
}: GatePolicyRowsProps) {
  const t = useT();
  const blockId = `${id}-block-gate`;
  const overrideId = `${id}-override`;
  const onOff = (on: boolean) =>
    on ? t("vulns.settings.defaults.on") : t("vulns.settings.defaults.off");
  const blockLabel = t("vulns.settings.gate.block.label");
  const overrideLabel = t("vulns.settings.gate.override.label");
  // The permission's reason comes first: it is the one that does not go away by changing the draft.
  // With scanning off only turning blocking on is held: a stored On can always be switched off.
  const blockLocked =
    block.locked ??
    (scanningOff && !block.checked ? t("vulns.settings.gate.block.needsScanning") : undefined);
  const paused = block.checked && scanningOff;
  // The needs-scanning reason is also drawn as a line under the switch, so it is readable without
  // hovering (D-02). A permission reason stays in the tooltip alone.
  const needsScanning = !block.locked && blockLocked !== undefined;
  const ids = rowIds(blockId);
  // NeedsTooltip dims a held switch to half opacity, which nearly erases the unchecked track (bg-input).
  // The outline keeps it drawn as a switch in both themes. NeedsTooltip and Switch stay as they are:
  // other switches share them.
  const heldSwitch = "data-unchecked:border-muted-foreground";
  const describedBy = [
    ids.helper,
    paused ? `${blockId}-paused` : undefined,
    block.error ? ids.error : undefined,
  ]
    .filter(Boolean)
    .join(" ");

  return (
    <>
      <PolicyRow
        id={blockId}
        label={blockLabel}
        helper={t("vulns.settings.gate.block.help", {
          threshold: thresholdText(t, threshold ?? undefined),
        })}
      >
        <div className="flex items-center gap-3">
          <NeedsTooltip reason={blockLocked}>
            <Switch
              id={`${blockId}-switch`}
              checked={block.checked}
              aria-labelledby={ids.title}
              aria-describedby={describedBy}
              className={cn(blockLocked && heldSwitch)}
              onCheckedChange={block.onChange}
            />
          </NeedsTooltip>
          <span className="text-sm" aria-hidden="true">
            {onOff(block.checked)}
          </span>
        </div>
        {needsScanning ? (
          // NeedsTooltip already gives the switch this sentence as its description, so a screen reader
          // does not hear it twice.
          <p
            id={`${blockId}-needs`}
            aria-hidden="true"
            className="flex items-center gap-1.5 text-xs text-muted-foreground"
          >
            <Info className="size-3.5 shrink-0" aria-hidden="true" />
            {blockLocked}
          </p>
        ) : null}
        {paused ? (
          <p
            id={`${blockId}-paused`}
            className="flex items-center gap-1.5 text-xs text-muted-foreground"
          >
            <Info className="size-3.5 shrink-0" aria-hidden="true" />
            {t("vulns.settings.gate.block.paused")}
          </p>
        ) : null}
        {block.error ? (
          <p id={ids.error} role="alert" className="text-sm text-destructive">
            {block.error}
          </p>
        ) : null}
        {block.origin}
      </PolicyRow>

      <PolicyRow
        id={overrideId}
        label={overrideLabel}
        helper={[
          t("vulns.settings.gate.override.help"),
          block.checked ? undefined : t("vulns.settings.gate.override.onlyWhileBlocking"),
        ]
          .filter(Boolean)
          .join(" ")}
      >
        <div className="flex items-center gap-3">
          <NeedsTooltip reason={override.locked}>
            <Switch
              id={`${overrideId}-switch`}
              checked={override.checked}
              aria-labelledby={rowIds(overrideId).title}
              aria-describedby={rowIds(overrideId).helper}
              className={cn(override.locked && heldSwitch)}
              onCheckedChange={override.onChange}
            />
          </NeedsTooltip>
          <span className="text-sm" aria-hidden="true">
            {onOff(override.checked)}
          </span>
        </div>
        {override.origin}
      </PolicyRow>
    </>
  );
}
