// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { Link } from "@tanstack/react-router";
import { ChevronRight, EllipsisVertical, Info } from "lucide-react";
import { type ReactNode, useEffect, useRef, useState } from "react";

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
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { Skeleton } from "@/components/ui/skeleton";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { CHANGED_MS } from "@/features/resources/frozen-rows";
import { FindingRows } from "@/features/vulns/finding-rows";
import type { FindingsSearch } from "@/features/vulns/findings-search";
import { MutedMarker, MuteItem } from "@/features/vulns/mute-item";
import { ScanNowButton, ScanNowItem, ScanProgress } from "@/features/vulns/scan-now";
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
export function GroupHeader({
  group,
  captionTip,
}: {
  group: VulnFindingsGroup;
  captionTip: boolean;
}) {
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
// for each standalone container, each with the stack the server says its container belongs to. The browser
// only names what the server listed. An image with stacks but no live container lists the stacks.
function holdersOf(image: VulnFindingsImage): Holder[] {
  const out: Holder[] = [];
  const seen = new Set<string>();
  for (const c of image.containers ?? []) {
    // Standalone containers are told apart by name: the same container name on two nodes (a
    // per-node helper, say) reads as one place, not the same words twice.
    const key = c.service ? `s|${c.service}` : `c|${c.stack ?? ""}|${c.name || c.id}`;
    if (seen.has(key)) continue;
    seen.add(key);
    const stack = c.stack || undefined;
    out.push(
      c.service
        ? { key, stack, service: c.service }
        : { key, stack, container: { id: c.id, name: c.name } },
    );
  }
  if (out.length === 0) {
    for (const stack of image.stacks ?? []) out.push({ key: `t|${stack}`, stack });
  }
  return out;
}

const HOLDERS_SHOWN = 3;

// HolderLine is "{{env}} · Stack {{stack}} · Service {{service}}" with each name a link. The server names
// a stack by its compose project name, which is not the stack's ID (managed stacks have a UUID, and
// stacks TierPlan found have their own route), so the stack links to the environment's stacks list
// searched by that name.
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
            to="/env/$envId/stacks"
            params={{ envId }}
            search={{ q: holder.stack }}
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
          <span key={holder.key} className="inline-flex items-center">
            <HolderLine envId={image.envId} envName={image.envName} holder={holder} />
            {index < shown.length - 1 ? "," : null}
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
  return (
    <FindingRows lines={lines} context={{ envId: image.envId, repository: image.repository }} />
  );
}

interface ImageRowProps {
  image: VulnFindingsImage;
  search: FindingsSearch;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  // The row's content changed on a refetch a moment ago: it is muted for CHANGED_MS.
  changed: boolean;
}

// ImageActions is the row's actions menu (D-14, D-16): Scan now for this image on its platform, and
// Mute alerts or Unmute alerts for its repository. It sits beside the row's button, not inside it. A
// scan the environment's summary lists for the image shows as running in the item, also after a reload.
function ImageActions({ image, name }: { image: VulnFindingsImage; name: string }) {
  const t = useT();
  const readable = usePermission("images.read", image.envId);
  // A scan of an image names it by its engine image ID or a reference, never by the content key.
  const imageId = (image.imageIds ?? [])[0];
  const runningJobId = useVulnSummary(
    image.envId,
    (summary) =>
      (summary.scans ?? []).find(
        (s) =>
          s.scope === "image" &&
          ((image.imageIds ?? []).includes(s.image) || (image.names ?? []).includes(s.image)) &&
          (s.platform === "" || s.platform === image.platform),
      )?.jobId ?? "",
    { enabled: readable },
  ).data;
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button
          type="button"
          variant="ghost"
          size="icon-sm"
          className="me-2 shrink-0 max-md:size-11"
          aria-label={t("vulns.page.actionsFor", { name })}
        >
          <EllipsisVertical aria-hidden="true" />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end">
        {imageId ? (
          <ScanNowItem
            envId={image.envId}
            target={{ kind: "image", image: imageId, platform: image.platform || undefined }}
            runningJobId={runningJobId || undefined}
          />
        ) : null}
        <MuteItem envId={image.envId} repository={image.repository} muted={image.muted} />
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

// ImageRow is one image: a button that opens its findings, with the name, the worst score and the
// counts, and the row's actions menu beside it. The name truncates, with the whole of it in a tooltip;
// the Muted marker is kept whole, so the name gives way first and the score never wraps.
function ImageRow({ image, search, open, onOpenChange, changed }: ImageRowProps) {
  const name = (image.names ?? [])[0] ?? image.key;
  const all = (image.names ?? []).join(", ") || image.key;
  const worst = worstBand(image.counts);
  const style = worst ? BAND_STYLE[worst] : undefined;
  const Icon = style?.icon;
  return (
    <Collapsible
      open={open}
      onOpenChange={onOpenChange}
      data-changed={changed || undefined}
      className={cn(
        "border-b transition-colors last:border-b-0 motion-reduce:transition-none",
        changed && "motion-safe:bg-muted",
      )}
    >
      <div className="flex items-center">
        <CollapsibleTrigger asChild>
          <button
            type="button"
            aria-expanded={open}
            className="flex min-h-14 min-w-0 flex-1 items-center gap-2 px-3 py-2 text-start focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none max-md:min-h-11 max-md:flex-wrap"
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
            {image.muted ? <MutedMarker /> : null}
            <span className="flex shrink-0 items-center gap-1 font-mono text-sm font-semibold">
              {Icon ? <Icon className={style?.tone} aria-hidden="true" /> : null}
              {image.worstScore.toFixed(1)}
            </span>
            <CountPills image={image} />
          </button>
        </CollapsibleTrigger>
        <ImageActions image={image} name={name} />
      </div>
      <WhereItRuns image={image} />
      <CollapsibleContent className="border-t">
        <ImageLines image={image} search={search} />
      </CollapsibleContent>
    </Collapsible>
  );
}

// What a row shows, as one string: when it differs after a refetch the row has changed.
function fingerprintOf(image: VulnFindingsImage): string {
  return JSON.stringify([
    image.counts,
    image.worstScore,
    image.fixable,
    image.unscored,
    image.muted,
    image.used,
  ]);
}

// useChangedRows names the rows whose content changed from one answer to the next, for CHANGED_MS. A
// first answer, and the first one after the filters change, flags nothing. It marks and never moves
// anything: the order and the members are the server's (UI-SPEC S1c).
function useChangedRows(
  groups: readonly VulnFindingsGroup[],
  resetKey: string,
): ReadonlySet<string> {
  const previous = useRef<{ resetKey: string; prints: Map<string, string> } | null>(null);
  const timers = useRef(new Set<ReturnType<typeof setTimeout>>());
  const [changed, setChanged] = useState<ReadonlySet<string>>(new Set());

  useEffect(() => {
    const prints = new Map<string, string>();
    for (const group of groups) {
      for (const image of group.images ?? []) prints.set(rowKey(image), fingerprintOf(image));
    }
    const before = previous.current;
    previous.current = { resetKey, prints };
    if (!before || before.resetKey !== resetKey) {
      setChanged(new Set());
      return;
    }
    const now = new Set<string>();
    for (const [key, print] of prints) {
      const old = before.prints.get(key);
      if (old !== undefined && old !== print) now.add(key);
    }
    if (now.size === 0) return;
    setChanged((prev) => new Set([...prev, ...now]));
    const timer = setTimeout(() => {
      timers.current.delete(timer);
      setChanged((prev) => {
        const out = new Set(prev);
        for (const key of now) out.delete(key);
        return out;
      });
    }, CHANGED_MS);
    timers.current.add(timer);
  }, [groups, resetKey]);

  useEffect(() => {
    const held = timers.current;
    return () => {
      for (const timer of held) clearTimeout(timer);
    };
  }, []);

  return changed;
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
  const changedRows = useChangedRows(groups, searchKey);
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
                changed={changedRows.has(key)}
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
