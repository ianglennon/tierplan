// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useState } from "react";

import { NeedsTooltip } from "@/components/needs-tooltip";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import {
  bandOfThreshold,
  formatThreshold,
  fromTenths,
  THRESHOLD_BAND_FLOORS,
  type ThresholdBand,
  toTenths,
} from "@/features/vulns/thresholds";
import { useT } from "@/i18n/use-t";
import { cn } from "@/lib/utils";

const BANDS: readonly ThresholdBand[] = ["critical", "high", "medium", "low"];
const CUSTOM = "custom";
const TOUCH = "max-md:h-11";

interface ThresholdFieldProps {
  // The id the controls are named from; the band select is `${id}-band` and the score `${id}-score`.
  id: string;
  // What the band select is called ("Notify at"), for assistive technology: the row's label sits
  // outside the field.
  label: string;
  // The threshold as the form holds it, or null while the score typed is not one the server would
  // take. It is read once, when the field is first drawn, to choose between a band and Custom; after
  // that the field keeps its own text.
  value: number | null;
  // Called with the threshold the person chose or typed, or null when what they typed is not a score
  // from 0.1 to 10.0 with one decimal (the same rule as the server's: toTenths).
  onChange: (next: number | null) => void;
  // Why the person may not change it (NeedsTooltip); absent when they may.
  locked?: string;
  // A refusal the card already knows of (the server's answer to a save). It is drawn as the field's
  // error until the card lifts it, which it does on the next edit.
  error?: string;
  // The id of the helper the row draws, so the controls point at it.
  describedBy?: string;
}

// ThresholdField is a CVSS threshold as a person sets it: a band (Critical, High, Medium, Low) whose
// floor is the threshold, or Custom with a score of one's own, from 0.1 to 10.0 with one decimal. A
// stored value that sits on no band floor opens as Custom. The conversion and the check are the
// helpers of thresholds.ts (the server keeps tenths); nothing here places a finding in a band.
export function ThresholdField({
  id,
  label,
  value,
  onChange,
  locked,
  error,
  describedBy,
}: ThresholdFieldProps) {
  const t = useT();
  const readOnly = locked !== undefined;
  const [custom, setCustom] = useState(() => value === null || bandOfThreshold(value) === CUSTOM);
  const [text, setText] = useState(() => (value === null ? "" : formatThreshold(value)));
  // A select that may not be changed is held shut rather than disabled, so it keeps its place in the
  // tab order and its reason opens on focus (NeedsTooltip).
  const [open, setOpen] = useState(false);

  const typed = text.trim();
  const invalid = custom && (typed === "" || toTenths(Number(typed)) === null);
  const message = invalid ? t("vulns.settings.threshold.error") : error;
  const errorId = `${id}-error`;
  const describedByIds = [message ? errorId : undefined, describedBy].filter(Boolean).join(" ");

  function chooseBand(next: string) {
    if (readOnly) return;
    if (next === CUSTOM) {
      setCustom(true);
      // The score starts from what the band stood for.
      const tenths = value === null ? null : toTenths(value);
      setText(tenths === null ? "" : formatThreshold(fromTenths(tenths)));
      return;
    }
    setCustom(false);
    onChange(THRESHOLD_BAND_FLOORS[next as ThresholdBand]);
  }

  function type(next: string) {
    if (readOnly) return;
    setText(next);
    const trimmed = next.trim();
    const tenths = trimmed === "" ? null : toTenths(Number(trimmed));
    onChange(tenths === null ? null : fromTenths(tenths));
  }

  const band = value === null ? CUSTOM : bandOfThreshold(value);
  const selected = custom || band === CUSTOM ? CUSTOM : band;

  return (
    <div className="flex flex-col gap-1.5">
      <div className="flex flex-wrap items-end gap-3">
        <Select
          value={selected}
          open={open && !readOnly}
          onOpenChange={setOpen}
          onValueChange={chooseBand}
        >
          <NeedsTooltip reason={locked}>
            <SelectTrigger
              id={`${id}-band`}
              aria-label={label}
              aria-describedby={describedByIds || undefined}
              className={cn("w-full md:w-56", TOUCH)}
            >
              <SelectValue />
            </SelectTrigger>
          </NeedsTooltip>
          <SelectContent>
            {BANDS.map((b) => (
              <SelectItem key={b} value={b}>
                {t(`vulns.settings.threshold.${b}`)}
              </SelectItem>
            ))}
            <SelectItem value={CUSTOM}>{t("vulns.settings.threshold.custom")}</SelectItem>
          </SelectContent>
        </Select>
        {selected === CUSTOM ? (
          <div className="flex flex-col gap-1.5">
            <Label htmlFor={`${id}-score`}>{t("vulns.settings.threshold.customLabel")}</Label>
            <NeedsTooltip reason={locked}>
              <Input
                id={`${id}-score`}
                type="number"
                inputMode="decimal"
                step="0.1"
                min="0.1"
                max="10"
                value={text}
                readOnly={readOnly}
                aria-invalid={message ? true : undefined}
                aria-describedby={describedByIds || undefined}
                className={cn("w-24", TOUCH)}
                onChange={(e) => type(e.target.value)}
              />
            </NeedsTooltip>
          </div>
        ) : null}
      </div>
      {selected === CUSTOM ? (
        <p className="text-xs text-muted-foreground">{t("vulns.settings.threshold.customHelp")}</p>
      ) : null}
      {message ? (
        <p id={errorId} role="alert" className="text-sm text-destructive">
          {message}
        </p>
      ) : null}
    </div>
  );
}
