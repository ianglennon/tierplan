// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useRouter, useRouterState } from "@tanstack/react-router";
import { useEffect } from "react";

import {
  type ServiceAccountDetail,
  ServiceAccountNotFoundError,
  serviceAccountQuery,
  serviceAccountsQuery,
} from "@/api/service-accounts";
import { NoPermission } from "@/components/full-page-state";
import { NotFound } from "@/components/not-found";
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { Spinner } from "@/components/ui/spinner";
import { AccessCard } from "@/features/access/access-card";
import { ServiceAccountAccountCard } from "@/features/access/service-account-account-card";
import { ServiceAccountBadge } from "@/features/access/service-account-badge";
import { ServiceAccountDetailsCard } from "@/features/access/service-account-details-card";
import { ServiceAccountTokensCard } from "@/features/access/service-account-tokens-card";
import { TeamsCard } from "@/features/access/teams-card";
import { UserStatusBadge } from "@/features/access/user-status-badge";
import { useDocumentTitle, usePermission } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";

function Breadcrumb({ name }: { name: string }) {
  const t = useT();
  const link = "rounded-sm text-accent-ink hover:underline";
  return (
    <nav aria-label={t("serviceAccounts.page.breadcrumbLabel")}>
      <ol className="flex flex-wrap items-center gap-x-2 text-xs text-muted-foreground [&>li:not(:last-child)]:after:ms-2 [&>li:not(:last-child)]:after:content-['/']">
        <li>
          <Link to="/settings" className={link}>
            {t("userpage.breadcrumb.settings")}
          </Link>
        </li>
        <li>
          <Link to="/settings/access" className={link}>
            {t("userpage.breadcrumb.access")}
          </Link>
        </li>
        <li>
          <Link to="/settings/access/service-accounts" className={link}>
            {t("serviceAccounts.page.crumb")}
          </Link>
        </li>
        <li className="min-w-0">
          <span aria-current="page" className="break-words">
            {name}
          </span>
        </li>
      </ol>
    </nav>
  );
}

// PageSkeleton holds the final layout while the account loads: the header and
// one block per card.
function PageSkeleton() {
  const t = useT();
  return (
    <div className="flex flex-col gap-8" aria-busy="true">
      <span role="status" className="sr-only">
        {t("serviceAccounts.page.loading")}
      </span>
      <div className="flex flex-col gap-2" aria-hidden="true">
        <Skeleton className="h-3 w-64" />
        <Skeleton className="h-8 w-48" />
      </div>
      <Skeleton className="h-32 w-full" aria-hidden="true" />
      <Skeleton className="h-32 w-full" aria-hidden="true" />
    </div>
  );
}

interface ServiceAccountPageProps {
  id: string;
}

// ServiceAccountPage is Settings > Access > Service accounts > {name}: the breadcrumb, the header
// (the name as the title, with the service-account badge and the status) and the cards, 32px
// apart. It offers no password, invite, reset, unlock, profile, session, instance-admin or
// owned-automation control: a service account has none of them. The page is for an instance
// admin, who holds users.manage; the server answers 403 again.
export function ServiceAccountPage({ id }: ServiceAccountPageProps) {
  const t = useT();
  const queryClient = useQueryClient();
  const router = useRouter();
  const allowed = usePermission("users.manage");
  const query = useQuery({ ...serviceAccountQuery(id), enabled: allowed });
  const account = query.data;
  useDocumentTitle(account?.name);
  // A link to a card lands on it once the page has loaded; the card does not exist while the
  // skeleton shows.
  const hash = useRouterState({ select: (s) => s.location.hash });
  useEffect(() => {
    if (account && hash) document.getElementById(hash)?.scrollIntoView();
  }, [account, hash]);

  if (!allowed) return <NoPermission />;
  if (query.error instanceof ServiceAccountNotFoundError) return <NotFound />;
  if (query.isError && !account) {
    return (
      <Alert variant="destructive">
        <AlertTitle>{t("serviceAccounts.page.loadFailed")}</AlertTitle>
        <AlertDescription className="flex flex-wrap items-center gap-3">
          <span>{t("serviceAccounts.page.loadFailedBody")}</span>
          <Button
            type="button"
            variant="outline"
            size="sm"
            className="max-md:h-11"
            disabled={query.isFetching}
            onClick={() => void query.refetch()}
          >
            {query.isFetching ? <Spinner aria-hidden="true" /> : null}
            {t("serviceAccounts.page.retry")}
          </Button>
        </AlertDescription>
      </Alert>
    );
  }
  if (!account) return <PageSkeleton />;

  // A change answers with the account as it now is; showing that at once and reading the list
  // again keeps the page and the table in step. Without an answer, both are read again.
  function changed(updated?: ServiceAccountDetail) {
    if (updated) queryClient.setQueryData(serviceAccountQuery(id).queryKey, updated);
    void queryClient.invalidateQueries({ queryKey: serviceAccountsQuery.queryKey });
  }

  // The account is gone: forget the page and go back to the list it came from.
  function deleted() {
    queryClient.removeQueries({ queryKey: serviceAccountQuery(id).queryKey });
    void queryClient.invalidateQueries({ queryKey: serviceAccountsQuery.queryKey });
    void router.navigate({ to: "/settings/access/service-accounts" });
  }

  return (
    <div className="flex flex-col gap-8">
      <header className="flex flex-col gap-2">
        <Breadcrumb name={account.name} />
        <h2 className="min-w-0 text-2xl font-semibold break-words">{account.name}</h2>
        <div className="flex flex-wrap items-center gap-2">
          <ServiceAccountBadge />
          <UserStatusBadge status={account.status} />
        </div>
      </header>
      <ServiceAccountDetailsCard account={account} onChanged={changed} />
      <AccessCard subject={{ type: "user", id: account.id, name: account.name }} />
      <TeamsCard
        user={{ id: account.id, username: account.name, teams: account.teams }}
        onChanged={() => changed()}
      />
      <ServiceAccountTokensCard account={account} onAccountDisabled={() => changed()} />
      <ServiceAccountAccountCard account={account} onChanged={changed} onDeleted={deleted} />
    </div>
  );
}
