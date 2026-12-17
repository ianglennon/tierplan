// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import type { ReactNode } from "react";

import { type ServiceAccount, serviceAccountsQuery } from "@/api/service-accounts";
import { TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { ServiceAccountBadge } from "@/features/access/service-account-badge";
import { ServiceAccountCreator } from "@/features/access/service-account-creator";
import { UserStatusBadge } from "@/features/access/user-status-badge";
import { TruncatedText } from "@/features/resources/resource-table";
import { useT } from "@/i18n/use-t";
import { cn } from "@/lib/utils";

// A row is 36px, and 44px under 768px for touch (D-64).
const ROW = "h-9 max-md:h-11";
const CELL = "px-3 py-0";

interface Column {
  id: string;
  header: string;
  className?: string;
  cell: (account: ServiceAccount) => ReactNode;
}

// ServiceAccountsTable is Settings > Access > Service accounts (D-21): a dense
// table of every service account with its status, teams, live tokens and
// creator. It renders names and descriptions as text only.
export function ServiceAccountsTable() {
  const t = useT();
  const query = useQuery(serviceAccountsQuery);
  const rows = query.data ?? [];

  const columns: Column[] = [
    {
      id: "name",
      header: t("serviceAccounts.list.columns.name"),
      cell: (a) => (
        <div className="flex min-w-0 flex-col">
          <div className="flex min-w-0 items-center gap-2">
            <Link
              to="/settings/access/service-accounts/$id"
              params={{ id: a.id }}
              className="min-w-0 rounded-sm text-accent-ink hover:underline"
            >
              <TruncatedText className="font-semibold">{a.name}</TruncatedText>
            </Link>
            <ServiceAccountBadge />
          </div>
          {a.description ? (
            <TruncatedText className="text-xs text-muted-foreground">{a.description}</TruncatedText>
          ) : null}
        </div>
      ),
    },
    {
      id: "status",
      header: t("serviceAccounts.list.columns.status"),
      cell: (a) => <UserStatusBadge status={a.status} />,
    },
    {
      id: "teams",
      header: t("serviceAccounts.list.columns.teams"),
      className: "tabular-nums",
      cell: (a) => a.teamCount,
    },
    {
      id: "tokens",
      header: t("serviceAccounts.list.columns.tokens"),
      className: "tabular-nums",
      cell: (a) => a.liveTokens,
    },
    {
      id: "createdBy",
      header: t("serviceAccounts.list.columns.createdBy"),
      cell: (a) => <ServiceAccountCreator name={a.createdBy} deleted={a.createdByDeleted} />,
    },
  ];

  return (
    <div className="flex flex-col gap-4">
      <div className="max-h-[calc(100dvh-18rem)] overflow-x-auto overflow-y-auto rounded-xl ring-1 ring-foreground/10">
        <table
          data-slot="table"
          aria-label={t("serviceAccounts.list.tableLabel")}
          className="w-full caption-bottom text-sm"
        >
          <TableHeader>
            <TableRow className={cn(ROW, "hover:bg-transparent")}>
              {columns.map((c) => (
                <TableHead
                  key={c.id}
                  className={cn(
                    "sticky top-0 z-10 h-12 bg-muted px-3 text-xs font-semibold text-muted-foreground max-md:h-12",
                    c.className,
                  )}
                >
                  {c.header}
                </TableHead>
              ))}
            </TableRow>
          </TableHeader>
          <TableBody>
            {rows.map((a) => (
              <TableRow key={a.id} className={ROW}>
                {columns.map((c) => (
                  <TableCell key={c.id} className={cn(CELL, c.className)}>
                    {c.cell(a)}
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
