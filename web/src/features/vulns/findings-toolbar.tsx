// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import type { VulnFindings } from "@/api/vuln-findings";
import { ToggleGroup, ToggleGroupItem } from "@/components/ui/toggle-group";
import type {
  FindingsGroup,
  FindingsSearch,
  FindingsSearchPatch,
  FindingsSeverity,
} from "@/features/vulns/findings-search";
import { useT } from "@/i18n/use-t";
import { cn } from "@/lib/utils";

// How a change reaches the URL: typing replaces the history entry, everything else pushes one.
export interface FindingsChangeOptions {
  replace?: boolean;
}

export interface FindingsToolbarProps {
  // The filters, parsed from the URL.
  search: FindingsSearch;
  // The server's answer, for the chip counts. Undefined while the first one is on its way: the chips
  // show their words without numbers and the toolbar stays usable.
  answer: VulnFindings | undefined;
  onChange: (patch: FindingsSearchPatch, options?: FindingsChangeOptions) => void;
}

// The chips, in the order they are drawn. "all" is the absence of a severity in the URL; "low" is never a
// chip (UI-SPEC Defaults item 6: "Low and above" is every finding).
const CHIPS = ["all", "medium", "high", "critical"] as const;
type Chip = (typeof CHIPS)[number];

interface SeverityChipsProps {
  // The severity in the URL; undefined is All.
  value: FindingsSeverity | undefined;
  // The server's counts of scored findings, taken before the severity chip. Never worked out here.
  counts: VulnFindings["chips"] | undefined;
  onChange: (severity: FindingsSeverity | undefined) => void;
  className?: string;
}

// SeverityChips is the single-select group of "or above" thresholds with the server's counts: exactly
// one chip is on, All when the URL names no severity. Pressing the pressed chip returns to All. A count
// of zero keeps the word and carries "None found" in the chip's accessible name, so it is never blank.
export function SeverityChips({ value, counts, onChange, className }: SeverityChipsProps) {
  const t = useT();
  return (
    <ToggleGroup
      type="single"
      role="group"
      variant="outline"
      size="sm"
      spacing={2}
      aria-label={t("vulns.page.severity.label")}
      value={value ?? "all"}
      onValueChange={(v) => {
        // A press of the chip that is on arrives as "": that is All.
        onChange(v === "medium" || v === "high" || v === "critical" ? v : undefined);
      }}
      className={cn("flex-wrap", className)}
    >
      {CHIPS.map((chip) => (
        <ToggleGroupItem
          key={chip}
          value={chip}
          className="aria-checked:border-ring aria-checked:text-ring max-md:h-11"
        >
          <ChipLabel chip={chip} n={counts?.[chip]} />
        </ToggleGroupItem>
      ))}
    </ToggleGroup>
  );
}

function ChipLabel({ chip, n }: { chip: Chip; n: number | undefined }) {
  const t = useT();
  if (n === undefined) return <>{t(`vulns.page.severity.name.${chip}`)}</>;
  if (n === 0) {
    return (
      <>
        {t(`vulns.page.severity.name.${chip}`)}{" "}
        <span className="sr-only">{t("vulns.page.severity.none")}</span>
      </>
    );
  }
  return <>{t(`vulns.page.severity.${chip}`, { n })}</>;
}

interface GroupByProps {
  value: FindingsGroup;
  onChange: (group: FindingsGroup) => void;
  className?: string;
}

// GroupBy is the By image / By CVE control. One of the two is always pressed: pressing the one that is on
// changes nothing.
function GroupBy({ value, onChange, className }: GroupByProps) {
  const t = useT();
  return (
    <ToggleGroup
      type="single"
      role="group"
      variant="outline"
      size="sm"
      spacing={2}
      aria-label={t("vulns.page.groupBy")}
      value={value}
      onValueChange={(v) => {
        if ((v === "image" || v === "cve") && v !== value) onChange(v);
      }}
      className={className}
    >
      <ToggleGroupItem
        value="image"
        className="aria-checked:border-ring aria-checked:text-ring max-md:h-11 max-md:flex-1"
      >
        {t("vulns.page.byImage")}
      </ToggleGroupItem>
      <ToggleGroupItem
        value="cve"
        className="aria-checked:border-ring aria-checked:text-ring max-md:h-11 max-md:flex-1"
      >
        {t("vulns.page.byCve")}
      </ToggleGroupItem>
    </ToggleGroup>
  );
}

// FindingsToolbar is the filter bar of the Vulnerabilities page (UI-SPEC S1, D-04). It only writes the
// URL: the server applies every filter and counts the chips, so nothing here filters or counts a row.
export function FindingsToolbar({ search, answer, onChange }: FindingsToolbarProps) {
  return (
    <div className="flex flex-col gap-2">
      <div className="flex flex-wrap items-center gap-2 max-md:[&>*]:min-w-0">
        <GroupBy value={search.group} onChange={(group) => onChange({ group })} />
      </div>
      <div className="flex flex-wrap items-center gap-2">
        <SeverityChips
          value={search.severity}
          counts={answer?.chips}
          onChange={(severity) => onChange({ severity })}
        />
      </div>
    </div>
  );
}
