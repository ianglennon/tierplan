// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { Link } from "@tanstack/react-router";
import { ChevronRight, Info } from "lucide-react";
import { type ReactNode, useEffect, useState } from "react";

import {
  linesOf,
  useVulnFindingLines,
  type VulnFindings,
  type VulnFindingsGroup,
  type VulnFindingsImage,
} from "@/api/vuln-findings";
import { useVulnSummary } from "@/api/vulns";
import { useNow } from "@/components/relative-time";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { Skeleton } from "@/components/ui/skeleton";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { FindingRows } from "@/features/vulns/finding-rows";
import type { FindingsSearch } from "@/features/vulns/findings-search";
import { ScanNowButton, ScanProgress } from "@/features/vulns/scan-now";
import { BAND_STYLE, BANDS, type Band, worstBand } from "@/features/vulns/severity";
import { useScanJob } from "@/features/vulns/use-scan-job";
import { usePermission } from "@/hooks/use-me";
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
  // Takes the caption's place while something runs for the environment, such as a scan's progress.
  progress?: ReactNode;
}

// EnvironmentHeader is the muted band over an environment's image rows: its name as a link, when it was
// last scanned, and a slot for the environment's action.
export function EnvironmentHeader({
  envId,
  envName,
  lastScanAt,
  captionTip,
  action,
  progress,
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
      <div className="flex items-center gap-1 text-xs text-muted-foreground">
        {progress ?? (lastScanAt ? <time dateTime={lastScanAt}>{caption}</time> : caption)}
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
      </div>
      {action ? <span className="ms-auto max-md:w-full">{action}</span> : null}
    </div>
  );
}

const ENV_TARGET = { kind: "environment" } as const;

// GroupHeader is an environment's header with its scan: when it was last scanned and Scan now at the
// right, which give way to the progress line and Cancel scan while a scan of the environment runs. A
// scan the environment's summary lists runs on after a reload. Nothing is offered for an environment
// the summary says is local or has scanning off, as the scan would only be refused (D-14).
function GroupHeader({ group, captionTip }: { group: VulnFindingsGroup; captionTip: boolean }) {
  const { envId } = group;
  const readable = usePermission("images.read", envId);
  const summary = useVulnSummary(envId, undefined, { enabled: readable });
  const data = summary.data;
  const listed = data?.scans?.find((s) => s.scope === "environment");
  const scan = useScanJob(envId, ENV_TARGET, listed?.jobId);
  const offered = readable && !(data && (data.local || !data.scanOn));
  return (
    <EnvironmentHeader
      envId={envId}
      envName={group.envName}
      lastScanAt={group.lastScanAt}
      captionTip={captionTip}
      progress={
        offered && scan.running ? (
          <ScanProgress envId={envId} target={ENV_TARGET} runningJobId={listed?.jobId} />
        ) : undefined
      }
      action={
        offered && !scan.running ? (
          <ScanNowButton envId={envId} target={ENV_TARGET} runningJobId={listed?.jobId} />
        ) : undefined
      }
    />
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

// One place the image runs: a swarm service (with its stack), or a standalone container.
interface Holder {
  key: string;
  stack?: string;
  service?: string;
  container?: { id: string; name: string };
}

// holdersOf reads the places the image runs from the row's containers: one for each swarm service and one
// for each standalone container. A swarm service belongs to the stack whose name starts its own
// ("web" for "web_app"); with a single stack the others belong to it. The browser only names what the
// server listed.
function holdersOf(image: VulnFindingsImage): Holder[] {
  const stacks = image.stacks ?? [];
  const stackOf = (service?: string): string | undefined =>
    (service ? stacks.find((s) => service.startsWith(`${s}_`)) : undefined) ??
    (stacks.length === 1 ? stacks[0] : undefined);
  const out: Holder[] = [];
  const seen = new Set<string>();
  for (const c of image.containers ?? []) {
    const key = c.service ? `s|${c.service}` : `c|${c.id}`;
    if (seen.has(key)) continue;
    seen.add(key);
    out.push(
      c.service
        ? { key, stack: stackOf(c.service), service: c.service }
        : { key, stack: stackOf(), container: { id: c.id, name: c.name } },
    );
  }
  if (out.length === 0) {
    for (const stack of stacks) out.push({ key: `t|${stack}`, stack });
  }
  return out;
}

const HOLDERS_SHOWN = 3;

// HolderLine is "{{env}} · Stack {{stack}} · Service {{service}}" with each name a link.
function HolderLine({
  envId,
  envName,
  holder,
}: {
  envId: string;
  envName: string;
  holder: Holder;
}) {
  const t = useT();
  const join = t("vulns.page.where.join");
  return (
    <span className="inline-flex flex-wrap items-center gap-x-1 break-all">
      <Link to="/env/$envId" params={{ envId }} className={LINK_CLASS}>
        {envName}
      </Link>
      {holder.stack ? (
        <span>
          {join}
          {t("vulns.page.where.stackLabel")}{" "}
          <Link
            to="/env/$envId/stacks/$stackId"
            params={{ envId, stackId: holder.stack }}
            className={LINK_CLASS}
          >
            {holder.stack}
          </Link>
        </span>
      ) : null}
      {holder.service ? (
        <span>
          {join}
          {t("vulns.page.where.serviceLabel")}{" "}
          <Link
            to="/env/$envId/services/$serviceId"
            params={{ envId, serviceId: holder.service }}
            className={LINK_CLASS}
          >
            {holder.service}
          </Link>
        </span>
      ) : null}
      {holder.container ? (
        <span>
          {join}
          {t("vulns.page.where.containerLabel")}{" "}
          <Link
            to="/env/$envId/containers/$containerId"
            params={{ envId, containerId: holder.container.id }}
            className={`font-mono ${LINK_CLASS}`}
          >
            {holder.container.name}
          </Link>
        </span>
      ) : null}
    </span>
  );
}

// WhereItRuns says where the image runs: the first three places, then "and N more" opening the rest,
// or that no container uses it. It sits beside the row's button and not inside it, as it holds links.
export function WhereItRuns({ image }: { image: VulnFindingsImage }) {
  const t = useT();
  const holders = holdersOf(image);
  const shown = holders.slice(0, HOLDERS_SHOWN);
  const more = holders.slice(HOLDERS_SHOWN);
  return (
    <div className="flex flex-wrap items-center gap-x-2 pe-3 ps-9 pb-2 text-xs text-muted-foreground">
      {holders.length === 0 ? (
        <span>{t("vulns.page.notUsed")}</span>
      ) : (
        shown.map((holder, index) => (
          <span key={holder.key}>
            {index > 0 ? ", " : null}
            <HolderLine envId={image.envId} envName={image.envName} holder={holder} />
          </span>
        ))
      )}
      {more.length > 0 ? (
        <Popover>
          <PopoverTrigger asChild>
            <Button variant="link" size="sm" className="h-auto p-0 text-xs max-md:min-h-11">
              {t("vulns.page.andMore", { n: more.length })}
            </Button>
          </PopoverTrigger>
          <PopoverContent align="start" className="flex w-80 flex-col gap-2 text-xs">
            {more.map((holder) => (
              <HolderLine
                key={holder.key}
                envId={image.envId}
                envName={image.envName}
                holder={holder}
              />
            ))}
          </PopoverContent>
        </Popover>
      ) : null}
    </div>
  );
}

// ImageLines loads the finding lines of one open row, with the page's filters, and draws them.
function ImageLines({ image, search }: { image: VulnFindingsImage; search: FindingsSearch }) {
  const t = useT();
  const query = useVulnFindingLines(image.envId, image.key, search, true);
  if (query.isPending) {
    return (
      <div aria-busy="true" className="flex flex-col gap-2 p-3">
        {[0, 1, 2].map((n) => (
          <Skeleton key={n} className="h-8 w-full" />
        ))}
      </div>
    );
  }
  if (query.isError) {
    return (
      <div role="alert" className="flex flex-wrap items-center gap-3 p-3 text-sm">
        <span>{t("vulns.page.lines.error")}</span>
        <Button variant="outline" size="sm" onClick={() => void query.refetch()}>
          {t("vulns.page.lines.retry")}
        </Button>
      </div>
    );
  }
  const lines = linesOf(query.data, image.envId, image.key);
  if (lines.length === 0) {
    return <p className="p-3 text-sm text-muted-foreground">{t("vulns.page.lines.empty")}</p>;
  }
  return <FindingRows lines={lines} />;
}

interface ImageRowProps {
  image: VulnFindingsImage;
  search: FindingsSearch;
  open: boolean;
  onOpenChange: (open: boolean) => void;
}

// ImageRow is one image: a button that opens its findings, with the name, the worst score and the
// counts. The name truncates, with the whole of it in a tooltip.
function ImageRow({ image, search, open, onOpenChange }: ImageRowProps) {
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
      <WhereItRuns image={image} />
      <CollapsibleContent className="border-t">
        <ImageLines image={image} search={search} />
      </CollapsibleContent>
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
          <GroupHeader group={group} captionTip={index === 0} />
          {(group.images ?? []).map((image) => {
            const key = rowKey(image);
            return (
              <ImageRow
                key={key}
                image={image}
                search={search}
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
