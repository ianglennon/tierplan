// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { type UseQueryResult, useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { RefreshCw } from "lucide-react";
import { useRef } from "react";

import { type Rollout, rolloutQuery } from "@/api/rollout";
import { NoPermission } from "@/components/full-page-state";
import { Button } from "@/components/ui/button";
import {
  Empty,
  EmptyContent,
  EmptyDescription,
  EmptyHeader,
  EmptyMedia,
  EmptyTitle,
} from "@/components/ui/empty";
import { Skeleton } from "@/components/ui/skeleton";
import { Steps } from "@/features/rollout/steps";
import { Summary } from "@/features/rollout/summary";
import { LoadFailed } from "@/features/settings/about-shared";
import { useArrival } from "@/features/settings/use-arrival";
import { useFocusKeeper } from "@/features/settings/use-focus-keeper";
import { useDocumentTitle, usePermission } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";

const KEY = "updateprogress";

// The hash of the address that the screen which waited for the server's update reloads to: whoever arrives by it is put
// on the page's heading.
export const PROGRESS_ANCHOR = "update-progress";

function Breadcrumb() {
  const t = useT();
  return (
    <nav aria-label={t(`${KEY}.breadcrumb.label`)}>
      <ol className="flex flex-wrap items-center gap-x-2 text-xs text-muted-foreground [&>li:not(:last-child)]:after:ms-2 [&>li:not(:last-child)]:after:content-['/']">
        <li>
          <Link to="/settings/about" className="rounded-sm text-accent-ink hover:underline">
            {t(`${KEY}.breadcrumb.about`)}
          </Link>
        </li>
        <li>
          <span aria-current="page">{t(`${KEY}.breadcrumb.page`)}</span>
        </li>
      </ol>
    </nav>
  );
}

function NothingYet() {
  const t = useT();
  return (
    <Empty>
      <EmptyHeader>
        <EmptyMedia variant="icon">
          <RefreshCw aria-hidden="true" />
        </EmptyMedia>
        <EmptyTitle>{t(`${KEY}.empty.title`)}</EmptyTitle>
        <EmptyDescription>{t(`${KEY}.empty.body`)}</EmptyDescription>
      </EmptyHeader>
      <EmptyContent>
        <Button asChild variant="outline" className="max-md:h-11">
          <Link to="/settings/about">{t(`${KEY}.empty.about`)}</Link>
        </Button>
      </EmptyContent>
    </Empty>
  );
}

function Body({ state }: { state: UseQueryResult<Rollout> }) {
  const t = useT();
  // After one good read, a later one that fails never takes the content away.
  if (state.data) {
    const { run, rows } = state.data;
    if (!run) return <NothingYet />;
    return (
      <>
        <Summary run={run} rows={rows} />
        {/* What a person opened or closed belongs to this run. */}
        <Steps key={run.id} run={run} rows={rows} />
      </>
    );
  }
  // A read that is tried again is pending once more: the alert stays, with the person's focus on it, until there is an
  // answer.
  if (state.isError || state.errorUpdateCount > 0) {
    return (
      <LoadFailed
        message={t(`${KEY}.loadFailed`)}
        retry={t(`${KEY}.retry`)}
        busy={state.isFetching}
        onRetry={() => void state.refetch()}
        buttonClassName="max-md:min-h-11"
        keepFocus
      />
    );
  }
  return (
    <div aria-busy="true" className="flex max-w-xl flex-col gap-2">
      <span className="sr-only" role="status">
        {t(`${KEY}.loading`)}
      </span>
      <Skeleton className="h-5 w-2/3" />
      <Skeleton className="h-5 w-1/2" />
      <Skeleton className="h-32 w-full" />
    </div>
  );
}

function Progress() {
  const t = useT();
  const section = useRef<HTMLElement>(null);
  const heading = useRef<HTMLHeadingElement>(null);
  useArrival(PROGRESS_ANCHOR, rolloutQuery.queryKey, section, heading);
  const state = useQuery(rolloutQuery);
  // What a new answer takes away may have the focus: the heading takes it then.
  const focusKeeper = useFocusKeeper(heading);
  return (
    <section
      ref={section}
      aria-labelledby="update-progress-heading"
      className="flex min-w-0 flex-col gap-8 text-sm"
      {...focusKeeper}
    >
      <div className="flex flex-col gap-2">
        <Breadcrumb />
        <h2
          ref={heading}
          id="update-progress-heading"
          tabIndex={-1}
          className="rounded-sm text-base font-semibold focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
        >
          {t(`${KEY}.title`)}
        </h2>
      </div>
      <Body state={state} />
    </section>
  );
}

// Settings > About > TierPlan update progress (FLEET-02, FLEET-03; D-31): where the latest update of TierPlan and of
// what it runs stands, step by step. It shows the latest update only and stays readable after its end. It names every
// environment and node, so it is for who may start an update; the server checks that again.
export function ProgressPage() {
  const t = useT();
  useDocumentTitle(t(`${KEY}.title`));
  const allowed = usePermission("self_update.manage");
  if (!allowed) return <NoPermission />;
  return <Progress />;
}
