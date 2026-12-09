// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery } from "@tanstack/react-query";
import { ChevronDown } from "lucide-react";
import { useId, useMemo } from "react";

import { environmentsQuery } from "@/api/environments";
import type { VulnFindings } from "@/api/vuln-findings";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { Label } from "@/components/ui/label";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { ToggleGroup, ToggleGroupItem } from "@/components/ui/toggle-group";
import { SearchBox } from "@/features/containers/container-list";
import { envList, envParam } from "@/features/stacks/list-search";
import { FindingsFilterSheet } from "@/features/vulns/filter-sheet";
import {
  anyFilterOn,
  CLEAR_FILTERS,
  type FindingsFixable,
  type FindingsGroup,
  type FindingsSearch,
  type FindingsSearchPatch,
  type FindingsSeverity,
  MAX_FINDINGS_QUERY,
} from "@/features/vulns/findings-search";
import { hasPermission, useMe } from "@/hooks/use-me";
import { useIsMobile } from "@/hooks/use-mobile";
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
      size="default"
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
      size="default"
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

interface EnvironmentPickerProps {
  // The env value in the URL: a comma list of environment IDs, or undefined for every environment.
  value: string | undefined;
  // The new value: undefined when every environment is chosen.
  onChange: (env: string | undefined) => void;
  className?: string;
}

// EnvironmentPicker is the multi-select of environments: a popover with a select-all row and a checkbox
// for each environment the user holds images.read on (the server leaves out any other, so a stray ID in
// the address is not offered and not counted). No ID in the URL, or every one, is "all"; the list never
// shows nothing, so the last ticked box stays.
export function EnvironmentPicker({ value, onChange, className }: EnvironmentPickerProps) {
  const t = useT();
  const id = useId();
  const { data: me } = useMe();
  const environments = useQuery(environmentsQuery);
  const options = useMemo(
    () =>
      (environments.data?.items ?? [])
        .filter((e) => hasPermission(me, "images.read", e.id))
        .map((e) => ({ id: e.id, name: e.name })),
    [environments.data, me],
  );
  const known = new Set(options.map((o) => o.id));
  const chosen = envList(value).filter((v) => known.has(v));
  const all = chosen.length === 0 || chosen.length === options.length;
  const selected = new Set(all ? options.map((o) => o.id) : chosen);

  function toggle(envId: string, on: boolean) {
    const next = new Set(selected);
    if (on) next.add(envId);
    else next.delete(envId);
    if (next.size === 0) return;
    onChange(
      next.size === options.length
        ? undefined
        : envParam(options.map((o) => o.id).filter((v) => next.has(v))),
    );
  }

  const only = chosen.length === 1 ? options.find((o) => o.id === chosen[0]) : undefined;
  const label = all
    ? t("vulns.page.environments.all")
    : (only?.name ?? t("vulns.page.environments.some", { count: chosen.length }));

  return (
    <Popover>
      <PopoverTrigger asChild>
        <Button
          variant="outline"
          className={cn("min-w-44 justify-between font-normal max-md:h-11", className)}
        >
          <span className="truncate">{label}</span>
          <ChevronDown aria-hidden="true" className="text-muted-foreground" />
        </Button>
      </PopoverTrigger>
      <PopoverContent align="start" className="w-72">
        <fieldset className="flex max-h-72 flex-col gap-1 overflow-y-auto">
          <legend className="sr-only">{t("vulns.page.environments.heading")}</legend>
          <div className="flex items-center gap-2 rounded-md px-1.5 py-1 max-md:py-2">
            <Checkbox
              id={`${id}-all`}
              checked={all}
              onCheckedChange={(on) => {
                if (on === true) onChange(undefined);
              }}
            />
            <Label htmlFor={`${id}-all`} className="flex-1 cursor-pointer font-medium">
              {t("vulns.page.environments.selectAll")}
            </Label>
          </div>
          {options.map((env) => {
            const boxId = `${id}-${env.id}`;
            return (
              <div
                key={env.id}
                className="flex items-center gap-2 rounded-md px-1.5 py-1 max-md:py-2"
              >
                <Checkbox
                  id={boxId}
                  checked={selected.has(env.id)}
                  onCheckedChange={(on) => toggle(env.id, on === true)}
                />
                <Label htmlFor={boxId} className="flex-1 cursor-pointer font-normal">
                  {env.name}
                </Label>
              </div>
            );
          })}
        </fieldset>
      </PopoverContent>
    </Popover>
  );
}

const FIX_VALUES = ["any", "fixable", "nofix"] as const;
const FIX_KEY: Record<(typeof FIX_VALUES)[number], string> = {
  any: "any",
  fixable: "available",
  nofix: "none",
};

interface FixSelectProps {
  value: FindingsFixable | undefined;
  onChange: (fixable: FindingsFixable | undefined) => void;
  id?: string;
  className?: string;
}

// FixSelect is the Any / Fix available / No fix yet choice. Any is no fixable in the URL.
export function FixSelect({ value, onChange, id, className }: FixSelectProps) {
  const t = useT();
  return (
    <Select
      value={value ?? "any"}
      onValueChange={(v) => onChange(v === "fixable" || v === "nofix" ? v : undefined)}
    >
      <SelectTrigger
        id={id}
        aria-label={t("vulns.page.fix.label")}
        className={cn("min-w-36 max-md:data-[size=default]:h-11", className)}
      >
        <SelectValue />
      </SelectTrigger>
      <SelectContent>
        {FIX_VALUES.map((v) => (
          <SelectItem key={v} value={v} className="max-md:min-h-11">
            {t(`vulns.page.fix.${FIX_KEY[v]}`)}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  );
}

interface ShowIgnoredProps {
  checked: boolean;
  onChange: (on: boolean) => void;
  className?: string;
}

// ShowIgnoredSwitch turns the ignored findings on: they are left out unless it is.
export function ShowIgnoredSwitch({ checked, onChange, className }: ShowIgnoredProps) {
  const t = useT();
  const id = useId();
  return (
    <div className={cn("flex items-center gap-2 max-md:min-h-11", className)}>
      <Switch id={id} checked={checked} onCheckedChange={onChange} />
      <Label htmlFor={id} className="cursor-pointer font-normal">
        {t("vulns.page.showIgnored")}
      </Label>
    </div>
  );
}

// FindingsToolbar is the filter bar of the Vulnerabilities page (UI-SPEC S1, D-04). It only writes the
// URL: the server applies every filter and counts the chips, so nothing here filters or counts a row.
// Row 1 holds the grouping, the search and the filters; row 2 the severity chips and Clear filters.
export function FindingsToolbar({ search, answer, onChange }: FindingsToolbarProps) {
  const t = useT();
  const mobile = useIsMobile();
  const searchBox = (
    <SearchBox
      value={search.q}
      onCommit={(q) => onChange({ q }, { replace: true })}
      label={t("vulns.page.searchLabel")}
      placeholder={t("vulns.page.search")}
      clearLabel={t("vulns.page.searchClear")}
      maxLength={MAX_FINDINGS_QUERY}
    />
  );

  // Under 768px: Group by on a row of its own, then the search beside the Filters button. Every other
  // filter is in the sheet. Nothing here scrolls sideways.
  if (mobile) {
    return (
      <div className="flex min-w-0 flex-col gap-2">
        <GroupBy
          value={search.group}
          onChange={(group) => onChange({ group })}
          className="w-full"
        />
        <div className="flex min-w-0 items-center gap-2">
          <div className="min-w-0 flex-1">{searchBox}</div>
          <FindingsFilterSheet search={search} answer={answer} onChange={onChange} />
        </div>
      </div>
    );
  }

  return (
    <div className="flex flex-col gap-2">
      <div className="flex flex-wrap items-center gap-2">
        <GroupBy value={search.group} onChange={(group) => onChange({ group })} />
        {searchBox}
        <EnvironmentPicker value={search.env} onChange={(env) => onChange({ env })} />
        <FixSelect value={search.fixable} onChange={(fixable) => onChange({ fixable })} />
        <ShowIgnoredSwitch
          checked={search.showIgnored === true}
          onChange={(on) => onChange({ showIgnored: on ? true : undefined })}
        />
      </div>
      <div className="flex flex-wrap items-center gap-2">
        <SeverityChips
          value={search.severity}
          counts={answer?.chips}
          onChange={(severity) => onChange({ severity })}
        />
        {anyFilterOn(search) ? (
          <Button variant="ghost" className="ms-auto" onClick={() => onChange(CLEAR_FILTERS)}>
            {t("vulns.page.clearFilters")}
          </Button>
        ) : null}
      </div>
    </div>
  );
}
