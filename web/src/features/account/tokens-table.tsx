// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { type ReactNode, useLayoutEffect, useState } from "react";

import type { TokenInfo } from "@/api/tokens";
import { RelativeTime } from "@/components/relative-time";
import { Badge } from "@/components/ui/badge";
import { Skeleton } from "@/components/ui/skeleton";
import { TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { useT } from "@/i18n/use-t";
import { formatAbsolute } from "@/lib/format";
import { cn } from "@/lib/utils";

// How many skeleton rows keep the layout stable while loading (UI-SPEC).
const SKELETON_ROWS = 4;

// A row is 48px: the Name cell holds two lines, the name over its hint.
const ROW = "h-12";
const CELL = "px-3 py-0";

const COLUMNS = [
  "name",
  "access",
  "environments",
  "created",
  "expires",
  "lastUsed",
  "lastIp",
  "actions",
] as const;

// useIsTruncated reports whether the element's content is cut off by its own width, so a cell is
// a tab stop only when its tooltip has something the page does not already show (UI-SPEC: the
// name cell is focusable "when truncated"). It measures on mount and again whenever the element
// is resized, and returns the ref callback to put on the element.
function useIsTruncated<T extends HTMLElement>(): [(node: T | null) => void, boolean] {
  const [node, setNode] = useState<T | null>(null);
  const [truncated, setTruncated] = useState(false);
  useLayoutEffect(() => {
    if (!node) return;
    const measure = () => setTruncated(node.scrollWidth > node.clientWidth);
    measure();
    if (typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(measure);
    observer.observe(node);
    return () => observer.disconnect();
  }, [node]);
  return [setNode, truncated];
}

// NameCell is the name cut to the column, with the whole name in a tooltip that
// opens on keyboard focus, and the hint under it. The hint is plain text: it
// identifies a token, it is not the secret, and it is never a control.
function NameCell({ token }: { token: TokenInfo }) {
  const [ref, truncated] = useIsTruncated<HTMLSpanElement>();
  return (
    <div className="flex min-w-0 flex-col gap-1">
      <Tooltip>
        <TooltipTrigger asChild>
          <span
            ref={ref}
            // Only a clipped name is a tab stop: the tooltip must open on keyboard focus (UI-SPEC D-66).
            tabIndex={truncated ? 0 : undefined}
            className="block max-w-56 truncate rounded-sm focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
          >
            {token.name}
          </span>
        </TooltipTrigger>
        <TooltipContent className="max-w-sm break-all">{token.name}</TooltipContent>
      </Tooltip>
      <span className="font-mono text-xs text-muted-foreground">{token.hint}</span>
    </div>
  );
}

function ExpiresCell({ token }: { token: TokenInfo }) {
  const t = useT();
  const [ref, truncated] = useIsTruncated<HTMLTimeElement>();
  if (!token.expiresAt) return <span>{t("tokens.never")}</span>;
  return (
    <div className="flex items-center gap-2">
      <Tooltip>
        <TooltipTrigger asChild>
          <time
            ref={ref}
            dateTime={token.expiresAt}
            // Only a clipped date is a tab stop; otherwise the absolute time is a hover tooltip.
            tabIndex={truncated ? 0 : undefined}
            className="block rounded-sm focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
          >
            {new Date(token.expiresAt).toLocaleDateString()}
          </time>
        </TooltipTrigger>
        <TooltipContent>{formatAbsolute(token.expiresAt)}</TooltipContent>
      </Tooltip>
      {token.expired ? <Badge variant="outline">{t("tokens.expired")}</Badge> : null}
    </div>
  );
}

interface TokensTableProps {
  // Absent while the tokens load.
  tokens?: readonly TokenInfo[];
  loading?: boolean;
  // The row action, such as a Revoke button.
  renderAction: (token: TokenInfo) => ReactNode;
}

// TokensTable is the owner's live tokens for the API tokens dialog: the name over
// its hint, mode, environments, created, expiry, last use and the address of
// that use (D-17). Rows come in the server's order, newest first; there is no
// client sort and no paging, as the most a person can hold is 50.
export function TokensTable({ tokens, loading, renderAction }: TokensTableProps) {
  const t = useT();
  return (
    <div className="max-h-80 overflow-x-auto overflow-y-auto rounded-xl ring-1 ring-foreground/10">
      <table
        data-slot="table"
        aria-busy={loading || undefined}
        aria-label={t("tokens.tableLabel")}
        className="w-full caption-bottom text-sm"
      >
        <TableHeader>
          <TableRow className={cn(ROW, "hover:bg-transparent")}>
            {COLUMNS.map((c) => (
              <TableHead
                key={c}
                className={cn(
                  "sticky top-0 z-10 h-12 bg-muted px-3 text-xs font-semibold whitespace-nowrap text-muted-foreground",
                  c === "actions" && "w-24 text-right",
                )}
              >
                {t(`tokens.columns.${c}`)}
              </TableHead>
            ))}
          </TableRow>
        </TableHeader>
        <TableBody>
          {loading || !tokens
            ? Array.from({ length: SKELETON_ROWS }, (_, i) => (
                // Placeholder rows have no identity of their own.
                // biome-ignore lint/suspicious/noArrayIndexKey: static skeleton rows
                <TableRow key={i} className={ROW}>
                  {COLUMNS.map((c) => (
                    <TableCell key={c} className={CELL}>
                      <Skeleton className="h-4 w-24" aria-hidden="true" />
                    </TableCell>
                  ))}
                </TableRow>
              ))
            : tokens.map((token) => (
                <TableRow
                  key={token.id}
                  className={cn(ROW, token.expired && "text-muted-foreground")}
                >
                  <TableCell className={CELL}>
                    <NameCell token={token} />
                  </TableCell>
                  <TableCell className={CELL}>
                    <Badge variant="secondary">{t("tokens.access")}</Badge>
                  </TableCell>
                  <TableCell className={CELL}>{t("tokens.environmentsAll")}</TableCell>
                  <TableCell className={cn(CELL, "whitespace-nowrap")}>
                    <RelativeTime value={token.createdAt} />
                  </TableCell>
                  <TableCell className={cn(CELL, "whitespace-nowrap")}>
                    <ExpiresCell token={token} />
                  </TableCell>
                  <TableCell className={cn(CELL, "whitespace-nowrap")}>
                    {token.lastUsedAt ? (
                      <RelativeTime value={token.lastUsedAt} />
                    ) : (
                      <span className="text-muted-foreground">{t("tokens.neverUsed")}</span>
                    )}
                  </TableCell>
                  <TableCell className={cn(CELL, "font-mono text-xs tabular-nums")}>
                    {token.lastUsedIp ? (
                      token.lastUsedIp
                    ) : (
                      <span className="text-muted-foreground">{t("tokens.missing")}</span>
                    )}
                  </TableCell>
                  <TableCell className={cn(CELL, "text-right")}>{renderAction(token)}</TableCell>
                </TableRow>
              ))}
        </TableBody>
      </table>
    </div>
  );
}
