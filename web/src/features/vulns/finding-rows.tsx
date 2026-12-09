// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { EllipsisVertical } from "lucide-react";
import { useRef, useState } from "react";

import type { VulnFinding } from "@/api/vuln-findings";
import type { VulnIgnore } from "@/api/vuln-ignores";
import { NeedsTooltip } from "@/components/needs-tooltip";
import { Button } from "@/components/ui/button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { Item, ItemGroup } from "@/components/ui/item";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { useEnvName } from "@/features/resources/use-env-name";
import { IgnoreDialog } from "@/features/vulns/ignore-dialog";
import { RemoveIgnoreDialog } from "@/features/vulns/remove-ignore-dialog";
import { IgnoredMarker, ScoreText, SeverityMark } from "@/features/vulns/score";
import { useIsMobile } from "@/hooks/use-mobile";
import { useNeeds } from "@/hooks/use-needs";
import { useT } from "@/i18n/use-t";
import { cn } from "@/lib/utils";

// A finding has no ID of its own: one vulnerability in one package of one image is one line.
function lineKey(line: VulnFinding): string {
  return `${line.vulnId}|${line.pkg}|${line.installed}`;
}

// uniqueKeys makes React keys of a list of identity strings that may repeat. The same package at the same
// version in two paths of one image gives two lines with one identity, so a repeat takes the number of
// its place among the equal ones (the server orders them, so the number is the same on each read).
export function uniqueKeys(identities: readonly string[]): string[] {
  const seen = new Map<string, number>();
  return identities.map((identity) => {
    const n = seen.get(identity) ?? 0;
    seen.set(identity, n + 1);
    return n === 0 ? identity : `${identity}#${n}`;
  });
}

// Truncated draws a long mono value on one line with the whole of it in a tooltip.
function Truncated({ value }: { value: string }) {
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <span
          // biome-ignore lint/a11y/noNoninteractiveTabindex: the tooltip must open on keyboard focus (UI-SPEC accessibility)
          tabIndex={0}
          className="block truncate rounded-sm font-mono focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
        >
          {value}
        </span>
      </TooltipTrigger>
      <TooltipContent className="break-all">{value}</TooltipContent>
    </Tooltip>
  );
}

// ScoreSlot is the line's score, or in the Unscored section the severity word the scanner gave.
function ScoreSlot({ line, unscored }: { line: VulnFinding; unscored?: boolean }) {
  if (unscored) return <span className="text-muted-foreground">{line.severity}</span>;
  return <ScoreText effective={line.effective} />;
}

function FixedText({ line }: { line: VulnFinding }) {
  const t = useT();
  return line.fixed ? (
    <Truncated value={line.fixed} />
  ) : (
    <span className="text-muted-foreground">{t("vulns.page.noFix")}</span>
  );
}

// The image a line belongs to, which an ignore is made from: its environment and its repository, as
// the findings route sends them.
export interface FindingContext {
  envId: string;
  repository: string;
}

// ignoreOf is the ignore a finding line says applies, in the form the remove confirmation and the
// DELETE take. The line carries only what the page shows, and the confirmation needs the ID, the
// vulnerability and the environment the ignore is kept in (none for one of every environment).
function ignoreOf(line: VulnFinding, envId: string): VulnIgnore | null {
  const ignore = line.ignore;
  if (!ignore) return null;
  return {
    category: ignore.category as VulnIgnore["category"],
    createdAt: ignore.createdAt ?? "",
    createdBy: ignore.createdBy ?? "",
    envId: ignore.scope === "all" ? null : envId,
    expired: false,
    expiresAt: ignore.expiresAt,
    id: ignore.id,
    pkg: line.pkg,
    reason: ignore.reason,
    repository: "",
    scope: ignore.scope,
    updatedAt: ignore.createdAt ?? "",
    updatedBy: ignore.createdBy ?? "",
    vulnId: line.vulnId,
  };
}

// FindingActions is the "Actions for {{vulnerability ID}}" menu of a scored finding line (D-15): "Ignore…"
// opens the ignore dialog filled in from the line, and under Show ignored an ignored line offers "Remove
// ignore" in its place. The permission is checked on the line's own environment (an ignore of every
// environment is the instance admin's to remove). Without it the item is unavailable with the reason,
// and with nothing that could grant it the menu is not drawn. The server decides either way, and the
// line only leaves the list through the refetch.
export function FindingActions({ line, context }: { line: VulnFinding; context: FindingContext }) {
  const t = useT();
  const { envId, repository } = context;
  const envName = useEnvName(envId);
  const here = useNeeds("vulns.ignore", envId);
  const everywhere = useNeeds("vulns.ignore_all");
  const [ignoring, setIgnoring] = useState(false);
  const [removing, setRemoving] = useState<VulnIgnore | null>(null);
  const trigger = useRef<HTMLButtonElement>(null);

  const removeFrom = line.ignored ? ignoreOf(line, envId) : null;
  const needs = removeFrom && removeFrom.envId === null ? everywhere : here;
  if (!needs.allowed && !needs.reason) return null;
  const reason = needs.reason
    ? removeFrom
      ? t("vulns.page.removeIgnoreNeeds", { needs: needs.reason })
      : t("vulns.page.ignoreNeeds", { needs: needs.reason, environment: envName })
    : undefined;
  const focusTrigger = () => trigger.current?.focus();

  return (
    <>
      <DropdownMenu>
        <DropdownMenuTrigger asChild>
          <Button
            ref={trigger}
            type="button"
            variant="ghost"
            size="icon-sm"
            className="max-md:size-11"
            aria-label={t("vulns.page.actionsFor", { name: line.vulnId })}
          >
            <EllipsisVertical aria-hidden="true" />
          </Button>
        </DropdownMenuTrigger>
        <DropdownMenuContent align="end">
          <NeedsTooltip reason={reason}>
            <DropdownMenuItem
              className="max-md:min-h-11"
              onSelect={() => {
                if (!needs.allowed) return;
                if (removeFrom) setRemoving(removeFrom);
                else setIgnoring(true);
              }}
            >
              {removeFrom ? t("vulns.ignore.remove") : t("vulns.page.ignoreAction")}
            </DropdownMenuItem>
          </NeedsTooltip>
        </DropdownMenuContent>
      </DropdownMenu>
      {ignoring ? (
        <IgnoreDialog
          mode="finding"
          open
          onOpenChange={(open) => !open && setIgnoring(false)}
          onClosed={focusTrigger}
          finding={{ vulnId: line.vulnId, pkg: line.pkg, repository, envId }}
        />
      ) : null}
      <RemoveIgnoreDialog
        ignore={removing}
        onOpenChange={(open) => !open && setRemoving(null)}
        onClosed={focusTrigger}
      />
    </>
  );
}

// FindingRows draws the finding lines of one image: a table from 768px, stacked cards below it. A line
// is drawn as the server sent it; an ignored one is dimmed, with its marker, and keeps its score. Long
// values wrap in a card and truncate in the table, so nothing scrolls sideways.
export function FindingRows({
  lines,
  unscored,
  context,
}: {
  lines: readonly VulnFinding[];
  // In the Unscored section the score slot holds the severity word the source gave.
  unscored?: boolean;
  // The image the lines belong to. With it every line has its actions menu; the Unscored section has
  // none, as an unscored finding has no score to act on.
  context?: FindingContext;
}) {
  const t = useT();
  const mobile = useIsMobile();
  const keys = uniqueKeys(lines.map(lineKey));

  if (mobile) {
    return (
      <ItemGroup className="gap-2 p-3">
        {lines.map((line, index) => (
          <Item
            key={keys[index]}
            variant="outline"
            className={cn(
              "flex-col flex-nowrap items-stretch gap-1",
              line.ignored && "text-muted-foreground",
            )}
          >
            <div className="flex items-center justify-between gap-2">
              <div className="flex flex-wrap items-center gap-x-2 text-sm">
                <SeverityMark band={line.band} />
                <ScoreSlot line={line} unscored={unscored} />
              </div>
              {context && !unscored ? <FindingActions line={line} context={context} /> : null}
            </div>
            <span className="font-mono text-sm font-semibold break-all">{line.vulnId}</span>
            <span className="font-mono text-sm break-all">{`${line.pkg} ${line.installed}`}</span>
            <span className="text-sm">
              {line.fixed
                ? t("vulns.page.fixedIn", { version: line.fixed })
                : t("vulns.page.noFix")}
            </span>
            {line.ignored ? (
              <span>
                <IgnoredMarker ignore={line.ignore} />
              </span>
            ) : null}
          </Item>
        ))}
      </ItemGroup>
    );
  }

  return (
    <Table className="table-fixed">
      <TableHeader>
        <TableRow>
          <TableHead className="w-32">{t("vulns.page.columns.severity")}</TableHead>
          <TableHead className="w-44">{t("vulns.page.columns.score")}</TableHead>
          <TableHead className="w-40">{t("vulns.page.columns.vulnerability")}</TableHead>
          {/* Package has a set width, and Installed and Fixed share what is left: distro versions are
              long, and the part that differs between them is at the end. */}
          <TableHead className="w-48">{t("vulns.page.columns.package")}</TableHead>
          <TableHead>{t("vulns.page.columns.installed")}</TableHead>
          <TableHead>{t("vulns.page.columns.fixed")}</TableHead>
          {context && !unscored ? (
            <TableHead className="w-12">
              <span className="sr-only">{t("vulns.page.columns.actions")}</span>
            </TableHead>
          ) : null}
        </TableRow>
      </TableHeader>
      <TableBody>
        {lines.map((line, index) => (
          <TableRow key={keys[index]} className={cn(line.ignored && "text-muted-foreground")}>
            <TableCell>
              <SeverityMark band={line.band} />
            </TableCell>
            <TableCell>
              <ScoreSlot line={line} unscored={unscored} />
            </TableCell>
            <TableCell className="font-mono font-semibold whitespace-nowrap">
              <span className="flex flex-wrap items-center gap-2">
                {line.vulnId}
                {line.ignored ? <IgnoredMarker ignore={line.ignore} /> : null}
              </span>
            </TableCell>
            <TableCell className="max-w-0">
              <Truncated value={line.pkg} />
            </TableCell>
            <TableCell className="max-w-0">
              <Truncated value={line.installed} />
            </TableCell>
            <TableCell className="max-w-0">
              <FixedText line={line} />
            </TableCell>
            {context && !unscored ? (
              <TableCell className="text-end">
                <FindingActions line={line} context={context} />
              </TableCell>
            ) : null}
          </TableRow>
        ))}
      </TableBody>
    </Table>
  );
}
