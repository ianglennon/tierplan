// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import type { UseQueryResult } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { RefreshCw } from "lucide-react";
import { type RefObject, useEffect, useRef, useState } from "react";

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
import { currentStep, Steps } from "@/features/rollout/steps";
import { StoppedBox } from "@/features/rollout/stopped-box";
import { Summary, toldOf } from "@/features/rollout/summary";
import { type Lost, useRolloutWatch } from "@/features/rollout/watch";
import { nameKey, rowLook } from "@/features/rollout/words";
import { LoadFailed, linkClass, UNFINISHED_GUIDE } from "@/features/settings/about-shared";
import { useArrival } from "@/features/settings/use-arrival";
import { useFocusKeeper } from "@/features/settings/use-focus-keeper";
import { useDocumentTitle, usePermission } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";
import { usePauseState } from "@/lib/updating";
import { cn } from "@/lib/utils";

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

// The sentence about the missing answer. After a long silence it is one sentence for every cause.
function lostKey(lost: Lost, long: boolean): string {
  return `${KEY}.lost.${long ? "long" : lost}`;
}

// The one line that stands above the status sentence while there is no answer (D-32). It is never an alert. While
// changes are held the banner above says after the same silence that TierPlan isn't answering, and has the guide.
function NoAnswer({ lost, long }: { lost: Lost; long: boolean }) {
  const t = useT();
  const { paused } = usePauseState();
  return (
    <div role="status" data-slot="update-lost" className="flex flex-col gap-1">
      <p>{t(long && paused ? `${KEY}.lost.asSeen` : lostKey(lost, long))}</p>
      {long && !paused ? (
        <a
          href={UNFINISHED_GUIDE}
          target="_blank"
          rel="noopener noreferrer"
          className={cn(linkClass, "inline-flex min-h-11 items-center self-start md:min-h-0")}
        >
          {t("common.updating.guide")}
        </a>
      ) : null}
    </div>
  );
}

interface Seen {
  run: string;
  step: number;
  // The parts that have a failed row, by environment and kind.
  failed: ReadonlySet<string>;
  lost: boolean;
}

// What is spoken (the UI spec's "Accessibility"): a change of the update's state or of its step, a part that failed, and
// the connection lost or back. Nothing on load, and nothing for a row, a count or a poll. The second of the pair says
// something in the same region, for a decision that changes none of these.
function useAnnouncement(data: Rollout | undefined, lost: Lost | null) {
  const t = useT();
  const [said, setSaid] = useState("");
  const was = useRef<Seen>(undefined);
  // After every draw: it speaks only of what differs from what was seen before, so a draw without news says nothing.
  useEffect(() => {
    const run = data?.run;
    if (!data || !run) return;
    const before = was.current;
    if (lost !== null) {
      // What the page shows meanwhile is old: it is compared again once there is an answer.
      if (!before || before.lost) return;
      was.current = { ...before, lost: true };
      setSaid(t(lostKey(lost, false)));
      return;
    }
    const failed = data.rows.filter((row) => row.state === "failed");
    const step = currentStep(run, data.rows);
    const now: Seen = {
      run: `${run.id}:${run.state}`,
      step: step.number,
      failed: new Set(failed.map((row) => `${row.environmentId}:${row.kind}`)),
      lost: false,
    };
    was.current = now;
    if (!before) return;
    const words: string[] = [];
    if (before.lost || before.run !== now.run) {
      const told = toldOf(run, data.rows);
      words.push(t(told.sentence, told.values));
    } else if (before.step !== now.step) {
      words.push(t(`${KEY}.announce.step`, { step: t(step.title), status: t(step.status) }));
    }
    const spoken = new Set(before.failed);
    for (const row of failed) {
      const part = `${row.environmentId}:${row.kind}`;
      if (spoken.has(part)) continue;
      spoken.add(part);
      const name = t(nameKey(row.kind), { node: row.node || row.environment });
      const state = t(rowLook(row.state).key);
      words.push(t(`${KEY}.announce.part`, { name, environment: row.environment, state }));
    }
    if (words.length > 0) setSaid(words.join(" "));
  });
  return [said, setSaid] as const;
}

function Body({
  state,
  lost,
  long,
  heading,
  announce,
}: {
  state: UseQueryResult<Rollout>;
  lost: Lost | null;
  long: boolean;
  heading: RefObject<HTMLHeadingElement | null>;
  announce: (words: string) => void;
}) {
  const t = useT();
  // After one good read, a later one that fails never takes the content away.
  if (state.data) {
    const { run, rows } = state.data;
    if (!run) return <NothingYet />;
    return (
      <>
        <div className="flex min-w-0 flex-col gap-4">
          {lost ? <NoAnswer lost={lost} long={long} /> : null}
          <Summary run={run} rows={rows} />
        </div>
        <StoppedBox
          run={run}
          rows={rows}
          lost={lost !== null}
          heading={heading}
          announce={announce}
        />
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
  const { state, lost, long } = useRolloutWatch();
  const [said, announce] = useAnnouncement(state.data, lost);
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
      <p role="status" aria-live="polite" data-slot="update-announcer" className="sr-only">
        {said}
      </p>
      <Body state={state} lost={lost} long={long} heading={heading} announce={announce} />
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
