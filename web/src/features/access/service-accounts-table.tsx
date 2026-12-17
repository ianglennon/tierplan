// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { EllipsisVertical } from "lucide-react";
import { type ReactNode, useState } from "react";

import {
  enableServiceAccount,
  type ServiceAccount,
  serviceAccountsQuery,
} from "@/api/service-accounts";
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { Empty, EmptyDescription, EmptyHeader, EmptyTitle } from "@/components/ui/empty";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Skeleton } from "@/components/ui/skeleton";
import { Spinner } from "@/components/ui/spinner";
import { TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { CreateServiceAccountDialog } from "@/features/access/create-service-account-dialog";
import { DeleteServiceAccountDialog } from "@/features/access/delete-service-account-dialog";
import { DisableServiceAccountDialog } from "@/features/access/disable-service-account-dialog";
import { ServiceAccountBadge } from "@/features/access/service-account-badge";
import { ServiceAccountCreator } from "@/features/access/service-account-creator";
import { UserStatusBadge } from "@/features/access/user-status-badge";
import { TruncatedText } from "@/features/resources/resource-table";
import { useT } from "@/i18n/use-t";
import { toastError, toastSuccess } from "@/lib/toast";
import { cn } from "@/lib/utils";

// A row is 36px, and 44px under 768px for touch (D-64).
const ROW = "h-9 max-md:h-11";
const CELL = "px-3 py-0";

// How many skeleton rows keep the layout stable while loading (UI-SPEC).
const SKELETON_ROWS = 6;

interface Column {
  id: string;
  header: string;
  className?: string;
  cell: (account: ServiceAccount) => ReactNode;
}

// matches says whether an account answers the search: a case-insensitive substring of its name or
// description.
function matches(account: ServiceAccount, query: string): boolean {
  const q = query.trim().toLowerCase();
  if (q === "") return true;
  return [account.name, account.description].some((v) => v.toLowerCase().includes(q));
}

interface RowActionsProps {
  account: ServiceAccount;
  onDisable: (account: ServiceAccount) => void;
  onEnable: (account: ServiceAccount) => void;
  onDelete: (account: ServiceAccount) => void;
}

// RowActions is the "Actions for {name}" menu (D-13): Open, then Disable for an active account or
// Enable for a disabled one, then Delete service account…. A service account has no password, no
// invite and no lock, and is never an instance admin, so none of those items exist.
function RowActions({ account, onDisable, onEnable, onDelete }: RowActionsProps) {
  const t = useT();
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button
          type="button"
          variant="ghost"
          size="icon-sm"
          className="max-md:size-11"
          aria-label={t("serviceAccounts.list.actionsFor", { name: account.name })}
        >
          <EllipsisVertical aria-hidden="true" />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end">
        <DropdownMenuItem asChild>
          <Link to="/settings/access/service-accounts/$id" params={{ id: account.id }}>
            {t("serviceAccounts.list.menu.open")}
          </Link>
        </DropdownMenuItem>
        {account.status === "disabled" ? (
          <DropdownMenuItem onSelect={() => onEnable(account)}>
            {t("serviceAccounts.list.menu.enable")}
          </DropdownMenuItem>
        ) : (
          <DropdownMenuItem onSelect={() => onDisable(account)}>
            {t("serviceAccounts.list.menu.disable")}
          </DropdownMenuItem>
        )}
        <DropdownMenuItem variant="destructive" onSelect={() => onDelete(account)}>
          {t("serviceAccounts.list.menu.delete")}
        </DropdownMenuItem>
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

// ServiceAccountsTable is Settings > Access > Service accounts (D-21): a
// search field and the caption above a dense table of every service account with its status,
// teams, live tokens and creator. The list is searched in the browser and never paged. It renders
// names and descriptions as text only. The Create button opens the
// create dialog, and each row has a menu to open, disable, enable or delete the account.
export function ServiceAccountsTable() {
  const t = useT();
  const query = useQuery(serviceAccountsQuery);
  const [search, setSearch] = useState("");
  const [createOpen, setCreateOpen] = useState(false);
  const [disableFor, setDisableFor] = useState<ServiceAccount | null>(null);
  const [deleteFor, setDeleteFor] = useState<ServiceAccount | null>(null);
  const queryClient = useQueryClient();
  const all = query.data ?? [];
  const failed = query.isError && !query.data;
  const loading = query.isPending;
  const empty = !loading && !failed && all.length === 0;
  const rows = all.filter((a) => matches(a, search));
  const noMatch = !loading && !failed && !empty && search.trim() !== "" && rows.length === 0;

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
    {
      id: "actions",
      header: t("serviceAccounts.list.columns.actions"),
      className: "w-12 text-right",
      cell: (a) => (
        <RowActions
          account={a}
          onDisable={setDisableFor}
          onEnable={(account) => void enable(account)}
          onDelete={setDeleteFor}
        />
      ),
    },
  ];

  const refresh = () =>
    void queryClient.invalidateQueries({ queryKey: serviceAccountsQuery.queryKey });

  // Enable runs at once: it asks nothing the admin has not already decided.
  async function enable(account: ServiceAccount) {
    const result = await enableServiceAccount(account.id);
    if (result.kind === "ok") {
      toastSuccess(t("serviceAccounts.list.toast.enabled", { name: account.name }));
    } else {
      toastError(t("serviceAccounts.account.errors.enableFailed", { name: account.name }));
    }
    refresh();
  }

  return (
    <div className="flex flex-col gap-4">
      <div
        className={cn(
          "flex flex-col gap-3 md:flex-row md:items-end",
          empty ? "md:justify-end" : "md:justify-between",
        )}
      >
        {empty ? null : (
          <div className="flex flex-col gap-1.5 md:w-80">
            <Label htmlFor="service-accounts-search" className="text-sm text-muted-foreground">
              {t("serviceAccounts.list.searchLabel")}
            </Label>
            <Input
              id="service-accounts-search"
              type="search"
              value={search}
              placeholder={t("serviceAccounts.list.searchPlaceholder")}
              autoComplete="off"
              className="h-11 md:h-8"
              onChange={(e) => setSearch(e.target.value)}
            />
          </div>
        )}
        {/* While there are no accounts this is the one primary action. */}
        <Button
          type="button"
          className="h-11 w-full md:h-8 md:w-auto"
          onClick={() => setCreateOpen(true)}
        >
          {t("serviceAccounts.list.create")}
        </Button>
      </div>

      {query.data && !empty ? (
        <p className="text-sm text-muted-foreground tabular-nums">
          {t("serviceAccounts.list.caption", { count: all.length })}
        </p>
      ) : null}

      {failed ? (
        <Alert variant="destructive">
          <AlertTitle>{t("serviceAccounts.list.loadFailed")}</AlertTitle>
          <AlertDescription className="flex flex-wrap items-center gap-3">
            <span>{t("serviceAccounts.list.loadFailedBody")}</span>
            <Button
              type="button"
              variant="outline"
              size="sm"
              className="max-md:h-11"
              disabled={query.isFetching}
              onClick={() => void query.refetch()}
            >
              {query.isFetching ? <Spinner aria-hidden="true" /> : null}
              {t("serviceAccounts.list.retry")}
            </Button>
          </AlertDescription>
        </Alert>
      ) : null}

      {noMatch ? (
        <p role="status" className="text-sm text-muted-foreground">
          {t("serviceAccounts.list.noMatch", { query: search.trim() })}
        </p>
      ) : null}

      {empty ? (
        <Empty className="border">
          <EmptyHeader>
            <EmptyTitle>{t("serviceAccounts.list.empty.title")}</EmptyTitle>
            <EmptyDescription>{t("serviceAccounts.list.empty.body")}</EmptyDescription>
          </EmptyHeader>
        </Empty>
      ) : null}

      {!failed && !noMatch && !empty ? (
        // The wrapper scrolls sideways on a phone (D-64) and, past the page height, down, so the
        // sticky header has something to stick to.
        <div className="max-h-[calc(100dvh-18rem)] overflow-x-auto overflow-y-auto rounded-xl ring-1 ring-foreground/10">
          {loading ? (
            <span role="status" className="sr-only">
              {t("serviceAccounts.list.loading")}
            </span>
          ) : null}
          <table
            data-slot="table"
            aria-busy={loading || undefined}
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
              {loading
                ? Array.from({ length: SKELETON_ROWS }, (_, i) => (
                    // Placeholder rows have no identity of their own.
                    // biome-ignore lint/suspicious/noArrayIndexKey: static skeleton rows
                    <TableRow key={i} className={ROW}>
                      {columns.map((c) => (
                        <TableCell key={c.id} className={cn(CELL, c.className)}>
                          <Skeleton className="h-4 w-24" aria-hidden="true" />
                        </TableCell>
                      ))}
                    </TableRow>
                  ))
                : rows.map((a) => (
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
      ) : null}

      <CreateServiceAccountDialog open={createOpen} onOpenChange={setCreateOpen} />
      <DisableServiceAccountDialog
        account={disableFor}
        onClose={() => setDisableFor(null)}
        onDone={() => setDisableFor(null)}
      />
      <DeleteServiceAccountDialog
        account={deleteFor}
        onClose={() => setDeleteFor(null)}
        onDone={() => setDeleteFor(null)}
      />
    </div>
  );
}
