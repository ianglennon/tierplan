// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { Link } from "@tanstack/react-router";
import { ChevronRight, Info } from "lucide-react";
import { type ReactNode, useEffect, useState } from "react";

import type { VulnFindings, VulnFindingsGroup, VulnFindingsImage } from "@/api/vuln-findings";
import { useNow } from "@/components/relative-time";
import { Badge } from "@/components/ui/badge";
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import type { FindingsSearch } from "@/features/vulns/findings-search";
import { BAND_STYLE, BANDS, type Band, worstBand } from "@/features/vulns/severity";
import { useT } from "@/i18n/use-t";
import { formatRelative } from "@/lib/format";
import { cn } from "@/lib/utils";

const LINK_CLASS =
  "rounded-sm text-accent-ink underline underline-offset-3 focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none max-md:inline-flex max-md:min-h-11 max-md:items-center";

// rowKey identifies an image row across refetches: the same image in two environments is two rows.
function rowKey(image: VulnFindingsImage): string {
  return `${image.envId}|${image.key}`;
}

interface EnvironmentHeaderProps {
  envId: string;
  envName: string;
  // When the environment's newest scan finished. Absent reads "Not scanned yet".
  lastScanAt?: string;
  // The first group's header says once what the list counts (UI-SPEC Defaults item 12).
  captionTip?: boolean;
  // The group's action, such as Scan now.
  action?: ReactNode;
}

// EnvironmentHeader is the muted band over an environment's image rows: its name as a link, when it was
// last scanned, and a slot for the environment's action.
export function EnvironmentHeader({
  envId,
  envName,
  lastScanAt,
  captionTip,
  action,
}: EnvironmentHeaderProps) {
  const t = useT();
  const now = useNow();
  const caption = lastScanAt
    ? t("vulns.page.lastScan", { when: formatRelative(lastScanAt, new Date(now), t) })
    : t("vulns.page.notScannedYet");
  return (
    <div className="flex min-h-9 flex-wrap items-center gap-x-3 gap-y-1 bg-muted px-3 py-1 max-md:min-h-11">
      <h2 className="min-w-0 text-xs font-semibold break-all">
        <Link to="/env/$envId" params={{ envId }} className={LINK_CLASS}>
          {envName}
        </Link>
      </h2>
      <span className="flex items-center gap-1 text-xs text-muted-foreground">
        {lastScanAt ? <time dateTime={lastScanAt}>{caption}</time> : caption}
        {captionTip ? (
          <Tooltip>
            <TooltipTrigger asChild>
              <button
                type="button"
                aria-label={t("vulns.page.captionTooltip")}
                className="inline-flex size-5 items-center justify-center rounded-sm focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none max-md:size-11"
              >
                <Info className="size-3.5" aria-hidden="true" />
              </button>
            </TooltipTrigger>
            <TooltipContent>{t("vulns.page.captionTooltip")}</TooltipContent>
          </Tooltip>
        ) : null}
      </span>
      {action ? <span className="ms-auto max-md:w-full">{action}</span> : null}
    </div>
  );
}

// CountPills is one outline badge for each band the image has lines in, then the fixable count as plain
// text. The counts and the bands are the server's.
function CountPills({ image }: { image: VulnFindingsImage }) {
  const t = useT();
  return (
    <span className="flex flex-wrap items-center justify-end gap-2">
      {BANDS.filter((band) => image.counts[band] > 0).map((band: Band) => {
        const style = BAND_STYLE[band];
        const Icon = style.icon;
        return (
          <Badge key={band} variant="outline" className="font-semibold">
            <Icon
              className={style.tone}
              aria-hidden="true"
              data-testid={`vuln-icon-${style.iconId}`}
            />
            {t("vulns.badge.vulnerable.band", {
              severity: t(`vulns.severity.${band}`),
              count: image.counts[band],
            })}
          </Badge>
        );
      })}
      {image.fixable > 0 ? (
        <span className="text-xs text-muted-foreground">
          {t("vulns.page.fixable", { count: image.fixable })}
        </span>
      ) : null}
    </span>
  );
}

interface ImageRowProps {
  image: VulnFindingsImage;
  open: boolean;
  onOpenChange: (open: boolean) => void;
}

// ImageRow is one image: a button that opens its findings, with the name, the worst score and the
// counts. The name truncates, with the whole of it in a tooltip.
function ImageRow({ image, open, onOpenChange }: ImageRowProps) {
  const name = (image.names ?? [])[0] ?? image.key;
  const all = (image.names ?? []).join(", ") || image.key;
  const worst = worstBand(image.counts);
  const style = worst ? BAND_STYLE[worst] : undefined;
  const Icon = style?.icon;
  return (
    <Collapsible open={open} onOpenChange={onOpenChange} className="border-b last:border-b-0">
      <CollapsibleTrigger asChild>
        <button
          type="button"
          aria-expanded={open}
          className="flex min-h-14 w-full items-center gap-2 px-3 py-2 text-start focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none max-md:min-h-11 max-md:flex-wrap"
        >
          <ChevronRight
            className={cn(
              "size-4 shrink-0 transition-transform motion-reduce:transition-none",
              open && "rotate-90",
            )}
            aria-hidden="true"
          />
          <Tooltip>
            <TooltipTrigger asChild>
              <span className="min-w-0 flex-1 truncate font-mono text-sm max-md:break-all max-md:whitespace-normal">
                {name}
              </span>
            </TooltipTrigger>
            <TooltipContent className="break-all">{all}</TooltipContent>
          </Tooltip>
          <span className="flex shrink-0 items-center gap-1 font-mono text-sm font-semibold">
            {Icon ? <Icon className={style?.tone} aria-hidden="true" /> : null}
            {image.worstScore.toFixed(1)}
          </span>
          <CountPills image={image} />
        </button>
      </CollapsibleTrigger>
      <CollapsibleContent />
    </Collapsible>
  );
}

interface ImageFindingsListProps {
  answer: VulnFindings;
  search: FindingsSearch;
}

// ImageFindingsList draws the By image answer: a header for each environment, then its image rows, in
// the order the server gave. It sorts, filters and counts nothing itself. Which rows are open is local
// state: it survives a refetch and resets when a filter changes.
export function ImageFindingsList({ answer, search }: ImageFindingsListProps) {
  const [open, setOpen] = useState<ReadonlySet<string>>(new Set());
  const searchKey = JSON.stringify(search);
  // biome-ignore lint/correctness/useExhaustiveDependencies: the open rows reset when the filters change
  useEffect(() => setOpen(new Set()), [searchKey]);

  const groups: VulnFindingsGroup[] = answer.groups ?? [];
  return (
    <div className="flex flex-col gap-4">
      {groups.map((group, index) => (
        <section
          key={group.envId}
          aria-label={group.envName}
          className="overflow-hidden rounded-md border"
        >
          <EnvironmentHeader
            envId={group.envId}
            envName={group.envName}
            lastScanAt={group.lastScanAt}
            captionTip={index === 0}
          />
          {(group.images ?? []).map((image) => {
            const key = rowKey(image);
            return (
              <ImageRow
                key={key}
                image={image}
                open={open.has(key)}
                onOpenChange={(next) =>
                  setOpen((prev) => {
                    const out = new Set(prev);
                    if (next) out.add(key);
                    else out.delete(key);
                    return out;
                  })
                }
              />
            );
          })}
        </section>
      ))}
    </div>
  );
}
