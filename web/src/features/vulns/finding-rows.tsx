// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import type { VulnFinding } from "@/api/vuln-findings";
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
import { IgnoredMarker, ScoreText, SeverityMark } from "@/features/vulns/score";
import { useIsMobile } from "@/hooks/use-mobile";
import { useT } from "@/i18n/use-t";
import { cn } from "@/lib/utils";

// A finding has no ID of its own: one vulnerability in one package of one image is one line.
function lineKey(line: VulnFinding): string {
  return `${line.vulnId}|${line.pkg}|${line.installed}`;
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
    <span className="font-mono">{line.fixed}</span>
  ) : (
    <span className="text-muted-foreground">{t("vulns.page.noFix")}</span>
  );
}

// FindingRows draws the finding lines of one image: a table from 768px, stacked cards below it. A line
// is drawn as the server sent it; an ignored one is dimmed, with its marker, and keeps its score. Long
// values wrap in a card and truncate in the table, so nothing scrolls sideways.
export function FindingRows({
  lines,
  unscored,
}: {
  lines: readonly VulnFinding[];
  // In the Unscored section the score slot holds the severity word the source gave.
  unscored?: boolean;
}) {
  const t = useT();
  const mobile = useIsMobile();

  if (mobile) {
    return (
      <ItemGroup className="gap-2 p-3">
        {lines.map((line) => (
          <Item
            key={lineKey(line)}
            variant="outline"
            className={cn(
              "flex-col flex-nowrap items-stretch gap-1",
              line.ignored && "text-muted-foreground",
            )}
          >
            <div className="flex flex-wrap items-center gap-x-2 text-sm">
              <SeverityMark band={line.band} />
              <ScoreSlot line={line} unscored={unscored} />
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
          <TableHead className="min-w-48">{t("vulns.page.columns.package")}</TableHead>
          <TableHead className="w-32">{t("vulns.page.columns.installed")}</TableHead>
          <TableHead className="w-32">{t("vulns.page.columns.fixed")}</TableHead>
        </TableRow>
      </TableHeader>
      <TableBody>
        {lines.map((line) => (
          <TableRow key={lineKey(line)} className={cn(line.ignored && "text-muted-foreground")}>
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
            <TableCell className="font-mono">{line.installed}</TableCell>
            <TableCell>
              <FixedText line={line} />
            </TableCell>
          </TableRow>
        ))}
      </TableBody>
    </Table>
  );
}
