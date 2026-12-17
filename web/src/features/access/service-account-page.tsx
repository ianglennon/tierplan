// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useRouterState } from "@tanstack/react-router";
import { Fragment, useEffect } from "react";

import {
  type ServiceAccountDetail,
  ServiceAccountNotFoundError,
  serviceAccountQuery,
  serviceAccountsQuery,
} from "@/api/service-accounts";
import { NoPermission } from "@/components/full-page-state";
import { NotFound } from "@/components/not-found";
import { RelativeTime } from "@/components/relative-time";
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { Spinner } from "@/components/ui/spinner";
import { AccessCard } from "@/features/access/access-card";
import { ServiceAccountBadge } from "@/features/access/service-account-badge";
import { TeamsCard } from "@/features/access/teams-card";
import { UserStatusBadge } from "@/features/access/user-status-badge";
import { SettingsCard } from "@/features/environments/settings-card";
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

// The creator as the Created row reads it: the username, then a muted "(deleted)" when that admin
// is gone.
function Creator({ account }: { account: ServiceAccountDetail }) {
  const t = useT();
  return (
    <span className="break-all">
      {account.createdBy}
      {account.createdByDeleted ? (
        <span className="text-muted-foreground"> {t("audit.deleted")}</span>
      ) : null}
    </span>
  );
}

// The "{{when}} by {{username}}" sentence has two parts that are components, so the translated
// sentence is cut at two markers and the parts are put back in between.
const WHEN = "%%when%%";
const WHO = "%%who%%";

function CreatedLine({ account }: { account: ServiceAccountDetail }) {
  const t = useT();
  const hasCreator = account.createdBy !== "";
  const sentence = hasCreator
    ? t("serviceAccounts.details.created.byCreator", { when: WHEN, username: WHO })
    : t("serviceAccounts.details.created.whenOnly", { when: WHEN });
  const parts = sentence.split(/(%%when%%|%%who%%)/);
  return (
    <>
      {parts.map((part, i) => {
        const key = `${i}:${part}`;
        if (part === WHEN) return <RelativeTime key={key} value={account.createdAt} />;
        if (part === WHO) return <Creator key={key} account={account} />;
        return <Fragment key={key}>{part}</Fragment>;
      })}
    </>
  );
}

// DetailsCard shows what a service account is: its name (which cannot change), that it cannot
// sign in, and when and by whom it was created.
function DetailsCard({ account }: { account: ServiceAccountDetail }) {
  const t = useT();
  return (
    <SettingsCard title={t("serviceAccounts.page.cards.details")} id="details">
      <dl className="grid grid-cols-[auto_minmax(0,1fr)] gap-x-6 gap-y-3 text-sm">
        <dt className="text-muted-foreground">{t("serviceAccounts.details.name.label")}</dt>
        <dd className="flex min-w-0 flex-col">
          <span className="font-medium break-all">{account.name}</span>
          <span className="text-xs text-muted-foreground">
            {t("serviceAccounts.details.name.caption")}
          </span>
        </dd>
        <dt className="text-muted-foreground">{t("serviceAccounts.details.signIn.label")}</dt>
        <dd>{t("serviceAccounts.details.signIn.value")}</dd>
        <dt className="text-muted-foreground">{t("serviceAccounts.details.created.label")}</dt>
        <dd className="min-w-0">
          <CreatedLine account={account} />
        </dd>
      </dl>
    </SettingsCard>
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

  // Team changes read the account and the list again.
  function teamsChanged() {
    void queryClient.invalidateQueries({ queryKey: serviceAccountQuery(id).queryKey });
    void queryClient.invalidateQueries({ queryKey: serviceAccountsQuery.queryKey });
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
      <DetailsCard account={account} />
      <AccessCard subject={{ type: "user", id: account.id, name: account.name }} />
      <TeamsCard
        user={{ id: account.id, username: account.name, teams: account.teams }}
        onChanged={teamsChanged}
      />
    </div>
  );
}
