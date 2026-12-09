// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import type { ReactNode } from "react";

import { NeedsTooltip } from "@/components/needs-tooltip";
import { Switch } from "@/components/ui/switch";
import { PolicyRow, rowIds } from "@/features/janitor/policy-row";
import { thresholdText } from "@/features/vulns/vuln-badge";
import { useT } from "@/i18n/use-t";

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
  block: GateSwitch;
  override: GateSwitch;
}

// GatePolicyRows are the two switch rows of the scanning settings (D-01, S6): "Block vulnerable
// images" and, as its dependent row below it, "Allow overrides". The environment card and the global
// defaults card both draw them, so the words and the states are the same; each card supplies the
// values, the locks and what a change does.
export function GatePolicyRows({ id, threshold, block, override }: GatePolicyRowsProps) {
  const t = useT();
  const blockId = `${id}-block-gate`;
  const overrideId = `${id}-override`;
  const onOff = (on: boolean) =>
    on ? t("vulns.settings.defaults.on") : t("vulns.settings.defaults.off");
  const blockLabel = t("vulns.settings.gate.block.label");
  const overrideLabel = t("vulns.settings.gate.override.label");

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
          <NeedsTooltip reason={block.locked}>
            <Switch
              id={`${blockId}-switch`}
              checked={block.checked}
              aria-labelledby={rowIds(blockId).title}
              aria-describedby={rowIds(blockId).helper}
              onCheckedChange={block.onChange}
            />
          </NeedsTooltip>
          <span className="text-sm" aria-hidden="true">
            {onOff(block.checked)}
          </span>
        </div>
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
