// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useInfiniteQuery } from "@tanstack/react-query";
import { getRouteApi, Link } from "@tanstack/react-router";
import type { ReactNode } from "react";

import { type AdminToken, adminTokensQuery } from "@/api/tokens";
import { RelativeTime } from "@/components/relative-time";
import { Badge } from "@/components/ui/badge";
import { TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { ServiceAccountBadge } from "@/features/access/service-account-badge";
import { UserStatusBadge } from "@/features/access/user-status-badge";
import {
  AccessCell,
  EnvironmentsCell,
  ExpiresCell,
  NameCell,
} from "@/features/account/tokens-table";
import { TruncatedText } from "@/features/resources/resource-table";
import { useT } from "@/i18n/use-t";
import { cn } from "@/lib/utils";

const route = getRouteApi("/_app/settings/access/tokens");

// A row is 48px: the Token cell holds two lines, the name over its hint.
const ROW = "h-12";
const CELL = "px-3 py-0";
// A cell that can hold more than two lines (a long environment list).
const TALL_CELL = "px-3 py-2";

type ColumnId =
  | "token"
  | "owner"
  | "status"
  | "access"
  | "environments"
  | "created"
  | "expires"
  | "lastUsed"
  | "lastIp";

interface Column {
  id: ColumnId;
  // The cell's classes, which a row may add to.
  className?: string;
  cell: (
    token: AdminToken,
    t: (key: string, options?: Record<string, unknown>) => string,
  ) => ReactNode;
}

// Owner is the owner's name as a link to the person or the service account, with the service
// account badge or the Disabled badge after it. An owner who was deleted is plain text with
// "(deleted)" and no link. The name is text, never markup.
function Owner({ owner }: { owner: AdminToken["owner"] }) {
  const t = useT();
  const service = owner.kind === "service";
  if (owner.deleted) {
    return (
      <span className="flex min-w-0 items-baseline gap-1">
        <TruncatedText className="max-w-48">{owner.name}</TruncatedText>
        <span className="shrink-0 text-muted-foreground">{t("audit.deleted")}</span>
      </span>
    );
  }
  const name = <TruncatedText className="max-w-48">{owner.name}</TruncatedText>;
  return (
    <div className="flex min-w-0 flex-wrap items-center gap-2">
      {service ? (
        <Link
          to="/settings/access/service-accounts/$id"
          params={{ id: owner.id }}
          className="min-w-0 rounded-sm text-accent-ink hover:underline"
        >
          {name}
        </Link>
      ) : (
        <Link
          to="/settings/access/users/$userId"
          params={{ userId: owner.id }}
          className="min-w-0 rounded-sm text-accent-ink hover:underline"
        >
          {name}
        </Link>
      )}
      {service ? <ServiceAccountBadge /> : null}
      {owner.disabled ? <UserStatusBadge status="disabled" /> : null}
    </div>
  );
}

// Status is the token's state in words: plain text for Active, a badge with text for the others.
function Status({ token }: { token: AdminToken }) {
  const t = useT();
  return (
    <div className="flex flex-col items-start gap-1">
      {token.status === "active" ? (
        <span>{t("adminTokens.status.active")}</span>
      ) : (
        <Badge variant={token.status === "revoked" ? "secondary" : "outline"}>
          {t(`adminTokens.status.${token.status}`)}
        </Badge>
      )}
    </div>
  );
}

// The columns, in the server's reading order. The header and the body are drawn from this one
// list, so a column is added here and nowhere else.
const COLUMNS: readonly Column[] = [
  {
    id: "token",
    cell: (token) => <NameCell token={{ name: token.name, hint: token.hint }} />,
  },
  { id: "owner", cell: (token) => <Owner owner={token.owner} /> },
  { id: "status", cell: (token) => <Status token={token} /> },
  {
    id: "access",
    cell: (token) => <AccessCell token={{ id: token.id, mode: token.mode }} writesOff={false} />,
  },
  {
    id: "environments",
    cell: (token) => (
      <EnvironmentsCell
        token={{
          envScope: token.envScope,
          // Whether the owner reaches an environment now is not told on this tab.
          envs: token.envs?.map((env) => ({ ...env, reachable: true })),
        }}
      />
    ),
  },
  {
    id: "created",
    className: "whitespace-nowrap",
    cell: (token) => <RelativeTime value={token.createdAt} />,
  },
  {
    id: "expires",
    className: "whitespace-nowrap",
    cell: (token) => (
      <ExpiresCell
        token={{ expiresAt: token.expiresAt, expired: token.status === "expired" }}
        showExpiredBadge={false}
      />
    ),
  },
  {
    id: "lastUsed",
    className: "whitespace-nowrap",
    cell: (token, t) =>
      token.lastUsedAt ? (
        <RelativeTime value={token.lastUsedAt} />
      ) : (
        <span className="text-muted-foreground">{t("tokens.neverUsed")}</span>
      ),
  },
  {
    id: "lastIp",
    className: "font-mono text-xs tabular-nums",
    cell: (token, t) =>
      token.lastUsedIp ? (
        token.lastUsedIp
      ) : (
        <span className="text-muted-foreground">{t("tokens.missing")}</span>
      ),
  },
];

// AdminTokensTable is Settings > Access > API tokens: every token on the server with its owner,
// newest first, as the server sends them. It renders names as text only and offers no way to
// create, edit or rotate somebody else's token.
export function AdminTokensTable() {
  const t = useT();
  const search = route.useSearch();
  const query = useInfiniteQuery(adminTokensQuery(search));
  const tokens = (query.data?.pages ?? []).flatMap((page) => page.items ?? []);

  return (
    <div className="flex flex-col gap-4">
      <div className="relative max-h-[calc(100dvh-18rem)] overflow-x-auto overflow-y-auto rounded-xl ring-1 ring-foreground/10">
        <table
          data-slot="table"
          aria-label={t("adminTokens.tableLabel")}
          className="w-full caption-bottom text-sm"
        >
          <TableHeader>
            <TableRow className={cn(ROW, "hover:bg-transparent")}>
              {COLUMNS.map((c) => (
                <TableHead
                  key={c.id}
                  className="sticky top-0 z-10 h-12 bg-muted px-3 text-xs font-semibold whitespace-nowrap text-muted-foreground"
                >
                  {t(`adminTokens.columns.${c.id}`)}
                </TableHead>
              ))}
            </TableRow>
          </TableHeader>
          <TableBody>
            {tokens.map((token) => (
              <TableRow
                key={token.id}
                className={cn(ROW, token.status !== "active" && "text-muted-foreground")}
              >
                {COLUMNS.map((c) => (
                  <TableCell
                    key={c.id}
                    className={cn(
                      c.id === "environments" && token.envScope === "listed" ? TALL_CELL : CELL,
                      c.className,
                    )}
                  >
                    {c.cell(token, t)}
                  </TableCell>
                ))}
              </TableRow>
            ))}
          </TableBody>
        </table>
      </div>
    </div>
  );
}
