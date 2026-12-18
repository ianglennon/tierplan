// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { type ReactNode, useLayoutEffect, useState } from "react";

import type { TokenInfo } from "@/api/tokens";
import { RelativeTime, useNow } from "@/components/relative-time";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { useT } from "@/i18n/use-t";
import { formatAbsolute, formatClock, formatRelative } from "@/lib/format";
import { cn } from "@/lib/utils";

// How many skeleton rows keep the layout stable while loading (UI-SPEC).
const SKELETON_ROWS = 4;

// A row is 48px: the Name cell holds two lines, the name over its hint.
const ROW = "h-12";
const CELL = "px-3 py-0";
// A cell that can hold more than two lines (environments, the writes-off marker, the overlap line).
const TALL_CELL = "px-3 py-2";

// How many environment names a cell shows before it collapses the rest into "+N more".
const MAX_ENVS = 3;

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

// OverlapLine is the third line of the Name cell: the old secret of a rotation still works until
// previousUntil. It shows only while that time is in the future by the shared 30 second clock, so it
// disappears at the next tick after the end (D-11). Its tooltip holds the absolute time.
function OverlapLine({ until }: { until: string }) {
  const t = useT();
  const now = useNow();
  const end = Date.parse(until);
  const clock = formatClock(until);
  if (Number.isNaN(end) || end <= now || !clock) return null;
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <span
          // biome-ignore lint/a11y/noNoninteractiveTabindex: the tooltip must open on keyboard focus (UI-SPEC D-66)
          tabIndex={0}
          className="w-fit rounded-sm text-xs text-muted-foreground focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
        >
          {t("tokens.overlap", { time: clock })}
        </span>
      </TooltipTrigger>
      <TooltipContent>{formatAbsolute(until)}</TooltipContent>
    </Tooltip>
  );
}

// RevokedLine is the third line of the Name cell of a token somebody else revoked: who did it and
// when, in words, with the absolute time in a tooltip that opens on keyboard focus. A revoker the
// server no longer knows reads "an admin"; a time that cannot be read is left out.
function RevokedLine({ at, by }: { at: string; by?: string | undefined }) {
  const t = useT();
  const now = useNow();
  const when = formatRelative(at, new Date(now), t);
  const name = by?.trim() ? by : undefined;
  let key = "tokens.revokedByUnknownNoTime";
  if (name && when) key = "tokens.revokedBy";
  else if (name) key = "tokens.revokedByNoTime";
  else if (when) key = "tokens.revokedByUnknown";
  const text = t(key, { name, when });
  const absolute = formatAbsolute(at);
  const line = (
    <span
      // biome-ignore lint/a11y/noNoninteractiveTabindex: the tooltip must open on keyboard focus (UI-SPEC D-66)
      tabIndex={0}
      className="w-fit rounded-sm text-xs text-muted-foreground focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
    >
      {text}
    </span>
  );
  if (!absolute) return line;
  return (
    <Tooltip>
      <TooltipTrigger asChild>{line}</TooltipTrigger>
      <TooltipContent>{absolute}</TooltipContent>
    </Tooltip>
  );
}

// hasOverlap says whether the Name cell will show its overlap line, so the cell can take the
// padding of a cell with three lines.
function hasOverlap(token: Pick<TokenInfo, "previousUntil" | "revokedAt">, now: number): boolean {
  if (token.revokedAt || !token.previousUntil) return false;
  const end = Date.parse(token.previousUntil);
  return !Number.isNaN(end) && end > now && formatClock(token.previousUntil) !== undefined;
}

// hasThirdLine says whether the Name cell shows a third line, an overlap or a revoke, so the cell
// can take the padding of a cell with three lines.
function hasThirdLine(
  token: Pick<TokenInfo, "previousUntil" | "revokedAt">,
  now: number,
): boolean {
  return !!token.revokedAt || hasOverlap(token, now);
}

// NameCell is the name cut to the column, with the whole name in a tooltip that
// opens on keyboard focus, and the hint under it. The hint is plain text: it
// identifies a token, it is not the secret, and it is never a control. While a
// rotation's old secret still works, a third line says until when; for a token somebody else
// revoked, the third line says who and when instead.
export function NameCell({
  token,
}: {
  token: Pick<TokenInfo, "name" | "hint"> &
    Partial<Pick<TokenInfo, "previousUntil" | "revokedAt" | "revokedBy">>;
}) {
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
      {token.revokedAt ? (
        <RevokedLine at={token.revokedAt} by={token.revokedBy} />
      ) : token.previousUntil ? (
        <OverlapLine until={token.previousUntil} />
      ) : null}
    </div>
  );
}

// writesOffId is the id of a row's writes-off marker, which the Rotate button points at.
export function writesOffId(token: Pick<TokenInfo, "id">): string {
  return `token-${token.id}-writes-off`;
}

// AccessCell is the mode badge as text, never colour alone, and, for a stored read-and-write
// token that acts as read-only now, the reason under it.
export function AccessCell({
  token,
  writesOff,
}: {
  token: Pick<TokenInfo, "id" | "mode">;
  writesOff: boolean;
}) {
  const t = useT();
  const write = token.mode === "write";
  return (
    <div className="flex flex-col items-start gap-1">
      <Badge variant={write ? "outline" : "secondary"}>
        {write ? t("tokens.mode.write") : t("tokens.mode.read")}
      </Badge>
      {write && writesOff ? (
        <span id={writesOffId(token)} className="max-w-44 text-xs text-muted-foreground">
          {t("tokens.writesOffMarker")}
        </span>
      ) : null}
    </div>
  );
}

// EnvName is one environment's name cut to the cell, in a tooltip with the whole name that opens
// on keyboard focus when the name is clipped, with "No access now" after it while the owner cannot
// reach the environment.
function EnvName({ env }: { env: TokenEnv }) {
  const t = useT();
  const [ref, truncated] = useIsTruncated<HTMLSpanElement>();
  return (
    <div className="flex min-w-0 items-baseline gap-1">
      <Tooltip>
        <TooltipTrigger asChild>
          <span
            ref={ref}
            tabIndex={truncated ? 0 : undefined}
            className="block max-w-40 truncate rounded-sm text-sm focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
          >
            {env.name}
          </span>
        </TooltipTrigger>
        <TooltipContent className="max-w-sm break-all">{env.name}</TooltipContent>
      </Tooltip>
      {env.reachable ? null : (
        <span className="shrink-0 text-xs text-muted-foreground">{t("tokens.envs.noAccess")}</span>
      )}
    </div>
  );
}

// EnvironmentsCell is "All" for a token that reaches every environment, and for a chosen set one
// name per line, up to three, then "+N more" with the rest in a tooltip. A set whose environments
// were all deleted says so and what to do about it.
export function EnvironmentsCell({ token }: { token: Pick<TokenInfo, "envScope" | "envs"> }) {
  const t = useT();
  if (token.envScope !== "listed") return <span>{t("tokens.environmentsAll")}</span>;
  const envs = token.envs ?? [];
  if (envs.length === 0) {
    return (
      <div className="flex flex-col gap-1">
        <span className="text-muted-foreground">{t("tokens.envs.noneLeft")}</span>
        <span className="text-xs text-muted-foreground">{t("tokens.envs.noneLeftHint")}</span>
      </div>
    );
  }
  const rest = envs.slice(MAX_ENVS);
  return (
    <div className="flex min-w-0 flex-col gap-1">
      {envs.slice(0, MAX_ENVS).map((env) => (
        <EnvName key={env.id} env={env} />
      ))}
      {rest.length > 0 ? (
        <Tooltip>
          <TooltipTrigger asChild>
            <span
              // biome-ignore lint/a11y/noNoninteractiveTabindex: the tooltip must open on keyboard focus (UI-SPEC D-66)
              tabIndex={0}
              className="w-fit rounded-sm text-xs text-muted-foreground focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
            >
              {t("tokens.envs.more", { count: rest.length })}
            </span>
          </TooltipTrigger>
          <TooltipContent className="max-w-sm">
            <ul className="flex flex-col gap-1">
              {rest.map((env) => (
                <li key={env.id} className="break-all">
                  {env.name}
                  {env.reachable ? null : (
                    <span className="ml-1 text-xs">{t("tokens.envs.noAccess")}</span>
                  )}
                </li>
              ))}
            </ul>
          </TooltipContent>
        </Tooltip>
      ) : null}
    </div>
  );
}

// A revoked token shows no "Expired" badge, whatever its expiry says; a table with a Status column
// of its own turns the badge off with showExpiredBadge.
export function ExpiresCell({
  token,
  showExpiredBadge = true,
}: {
  token: Pick<TokenInfo, "expiresAt" | "expired"> & Partial<Pick<TokenInfo, "revokedAt">>;
  showExpiredBadge?: boolean;
}) {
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
      {token.expired && showExpiredBadge && !token.revokedAt ? (
        <Badge variant="outline">{t("tokens.expired")}</Badge>
      ) : null}
    </div>
  );
}

type TokenEnv = NonNullable<TokenInfo["envs"]>[number];

interface TokensTableProps {
  // Absent while the tokens load.
  tokens?: readonly TokenInfo[];
  loading?: boolean;
  // Whether API tokens are on for the instance. The writes-off marker shows only while they are.
  apiTokensEnabled?: boolean;
  // Whether read-and-write tokens may write now. While off, a stored write token acts as read-only.
  writesEnabled?: boolean;
  // Rotate is offered on every row when this is set. It sits before the row action.
  onRotate?: (token: TokenInfo) => void;
  // Hands the dialog each row's Rotate button (null when the row goes), so it can focus the one for a
  // token by its ID.
  rotateRef?: (id: string, button: HTMLButtonElement | null) => void;
  // A request is in flight elsewhere (a revoke), or the owner cannot take a new secret: Rotate waits,
  // as the row action does.
  busy?: boolean;
  // The id of an element that says why Rotate waits when busy is set for a reason other than a
  // request in flight; every Rotate button points at it with aria-describedby.
  rotateDescribedBy?: string;
  // The row action, such as a Revoke button.
  renderAction: (token: TokenInfo) => ReactNode;
}

// TokensTable is the owner's live tokens for the API tokens dialog: the name over
// its hint, mode, environments, created, expiry, last use and the address of
// that use (D-17). Rows come in the server's order, newest first; there is no
// client sort and no paging, as the most a person can hold is 50.
export function TokensTable({
  tokens,
  loading,
  apiTokensEnabled = true,
  writesEnabled = true,
  onRotate,
  rotateRef,
  busy = false,
  rotateDescribedBy,
  renderAction,
}: TokensTableProps) {
  const t = useT();
  const now = useNow();
  const writesOff = apiTokensEnabled && !writesEnabled;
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
                  c === "actions" && "w-40 text-right",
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
                  className={cn(ROW, (token.expired || token.revokedAt) && "text-muted-foreground")}
                >
                  <TableCell className={hasThirdLine(token, now) ? TALL_CELL : CELL}>
                    <NameCell token={token} />
                  </TableCell>
                  <TableCell className={writesOff && token.mode === "write" ? TALL_CELL : CELL}>
                    <AccessCell token={token} writesOff={writesOff} />
                  </TableCell>
                  <TableCell className={token.envScope === "listed" ? TALL_CELL : CELL}>
                    <EnvironmentsCell token={token} />
                  </TableCell>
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
                  <TableCell className={cn(CELL, "text-right")}>
                    <div className="flex justify-end gap-2">
                      {onRotate && !token.revokedAt ? (
                        <Button
                          ref={(button) => rotateRef?.(token.id, button)}
                          type="button"
                          variant="outline"
                          size="sm"
                          className="max-md:h-11"
                          // Off while API tokens are off, and for a stored write token while writes
                          // are off, then pointing at the marker that says why (D-16). An expired
                          // token can still be rotated (D-10).
                          disabled={
                            busy || !apiTokensEnabled || (writesOff && token.mode === "write")
                          }
                          aria-describedby={
                            [
                              writesOff && token.mode === "write" ? writesOffId(token) : undefined,
                              rotateDescribedBy,
                            ]
                              .filter(Boolean)
                              .join(" ") || undefined
                          }
                          aria-label={t("tokens.rotate.label", { name: token.name })}
                          onClick={() => onRotate(token)}
                        >
                          {t("tokens.rotate.button")}
                        </Button>
                      ) : null}
                      {token.revokedAt ? null : renderAction(token)}
                    </div>
                  </TableCell>
                </TableRow>
              ))}
        </TableBody>
      </table>
    </div>
  );
}
