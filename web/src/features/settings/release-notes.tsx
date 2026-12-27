// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { type UseQueryResult, useQuery } from "@tanstack/react-query";
import { CatchBoundary } from "@tanstack/react-router";
import { ChevronDown, ChevronRight } from "lucide-react";
import { lazy, Suspense, useRef, useState } from "react";

import { type ReleaseNote, type ReleaseNotesList, releaseNotesQuery } from "@/api/releases";
import { Button } from "@/components/ui/button";
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import { Separator } from "@/components/ui/separator";
import { Skeleton } from "@/components/ui/skeleton";
import { LoadFailed, linkClass } from "@/features/settings/about-shared";
import { useT } from "@/i18n/use-t";
import { cn } from "@/lib/utils";

declare const __TIERPLAN_SOURCE_URL__: string;

const KEY = "settings.about.updates.notes";

// The releases page. It and each release's own page are built from the build's source URL and the
// version, never from an address the server or the notes give.
const RELEASES = `${__TIERPLAN_SOURCE_URL__}/releases`;

// The Markdown packages are large and only an admin with an offer needs them, so they load with the
// first notes that are shown and never with the page (D-26).
const Markdown = lazy(() =>
  import("@/features/settings/release-notes-markdown").then((m) => ({
    default: m.ReleaseNotesMarkdown,
  })),
);

// A link on its own line is 44px high under 768px.
const standalone = cn(linkClass, "inline-flex h-11 items-center md:h-8");

function Loading() {
  const t = useT();
  return (
    <div aria-busy="true" className="flex max-w-xl flex-col gap-2">
      <span role="status" className="sr-only">
        {t(`${KEY}.loading`)}
      </span>
      <Skeleton className="h-5 w-2/3" />
      <Skeleton className="h-5 w-1/2" />
    </div>
  );
}

// The code that draws the notes did not load. The page does not ask for it a second time, so the way
// on is to load the page again.
function ChunkFailed() {
  const t = useT();
  return (
    <LoadFailed
      message={t(`${KEY}.chunkFailed`)}
      retry={t(`${KEY}.reload`)}
      busy={false}
      onRetry={() => window.location.reload()}
      buttonClassName="max-md:min-h-11"
    />
  );
}

// The notes of one release, whole, in a region that scrolls (D-44). Missing notes are not told as
// such while the server can still be fetching them.
function Notes({
  release,
  url,
  fetching,
  height,
}: {
  release: ReleaseNote;
  url: string;
  fetching: boolean;
  height: string;
}) {
  const t = useT();
  const { version, body, truncated, missing } = release;
  if (missing) return fetching ? <Loading /> : <p>{t(`${KEY}.missing`)}</p>;
  if (body === "") return <p>{t(`${KEY}.empty`)}</p>;
  return (
    <CatchBoundary getResetKey={() => version} errorComponent={ChunkFailed}>
      {/* A native scroll: ScrollArea's viewport widens to its longest line. */}
      {/* biome-ignore lint/a11y/useSemanticElements: the region the UI spec names. */}
      <div
        role="region"
        // biome-ignore lint/a11y/noNoninteractiveTabindex: a region that scrolls has to take the focus.
        tabIndex={0}
        aria-label={t(`${KEY}.disclosure`, { version })}
        className={cn(
          "min-w-0 overflow-y-auto rounded-md border p-4 focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none",
          height,
        )}
      >
        <Suspense fallback={<Loading />}>
          <Markdown text={body} />
          {truncated ? (
            <p className="mt-2">
              {t(`${KEY}.truncated`)}{" "}
              <a href={url} target="_blank" rel="noopener noreferrer" className={linkClass}>
                {t(`${KEY}.fullNotes`)}
                <span className="sr-only"> {t(`${KEY}.newTab`)}</span>
              </a>
            </p>
          ) : null}
        </Suspense>
      </div>
    </CatchBoundary>
  );
}

// One release. Radix renders nothing inside a closed one, so its Markdown is not drawn until it is
// opened.
function Release({
  release,
  newest,
  fetching,
  height,
}: {
  release: ReleaseNote;
  newest: boolean;
  fetching: boolean;
  height: string;
}) {
  const t = useT();
  const [open, setOpen] = useState(newest);
  const { version } = release;
  const url = `${RELEASES}/tag/${encodeURIComponent(version)}`;
  return (
    <Collapsible open={open} onOpenChange={setOpen} className="flex min-w-0 flex-col gap-2">
      <div className="flex flex-wrap items-center justify-between gap-x-4">
        <h3 className="max-w-full min-w-0">
          <CollapsibleTrigger asChild>
            <Button
              type="button"
              variant="ghost"
              className="h-auto min-h-11 max-w-full shrink justify-start gap-2 px-2 py-1 text-left text-sm font-semibold whitespace-normal wrap-anywhere md:min-h-8"
            >
              {open ? <ChevronDown aria-hidden="true" /> : <ChevronRight aria-hidden="true" />}
              {t(`${KEY}.disclosure`, { version })}
            </Button>
          </CollapsibleTrigger>
        </h3>
        <a
          href={url}
          target="_blank"
          rel="noopener noreferrer"
          aria-label={t(`${KEY}.githubAria`, { version })}
          className={standalone}
        >
          {t(`${KEY}.github`)}
        </a>
      </div>
      <CollapsibleContent>
        <Notes release={release} url={url} fetching={fetching} height={height} />
      </CollapsibleContent>
    </Collapsible>
  );
}

function Body({
  notes,
  fetching,
  height,
}: {
  notes: UseQueryResult<ReleaseNotesList>;
  fetching: boolean;
  height: string;
}) {
  const t = useT();
  if (notes.data) {
    const { releases, olderOmitted } = notes.data;
    return (
      <>
        {releases.map((release, i) => (
          <Release
            key={release.version}
            release={release}
            newest={i === 0}
            fetching={fetching}
            height={height}
          />
        ))}
        {olderOmitted ? (
          <p className="text-muted-foreground">
            {t(`${KEY}.older`, { count: releases.length })}{" "}
            <a
              href={RELEASES}
              target="_blank"
              rel="noopener noreferrer"
              aria-label={t(`${KEY}.allReleasesAria`)}
              className={standalone}
            >
              {t(`${KEY}.allReleases`)}
            </a>
          </p>
        ) : null}
      </>
    );
  }
  if (notes.isError) {
    return (
      <LoadFailed
        message={t(`${KEY}.loadFailed`)}
        retry={t("settings.about.updates.retry")}
        busy={notes.isFetching}
        onRetry={() => void notes.refetch()}
        buttonClassName="max-md:min-h-11"
      />
    );
  }
  return <Loading />;
}

// The notes of every release above the running version up to the offered one, newest first, ten at
// most, under a separator of their own (REL-04; D-27, D-28). The server sends them as text and the
// browser never asks GitHub for them. With no release to list, nothing is drawn.
//
// checking says that a check is running. It stores the offer first and fetches the notes after it,
// so an answer read meanwhile can lack notes that are on their way. That holds until the notes are
// read again, which the section does when the check ends.
//
// The update dialog shows the notes among blocks of its own: it leaves the separator out and gives
// each release a lower region.
export function ReleaseNotes({
  offer,
  checking,
  separator = true,
  regionClassName = "max-h-96",
}: {
  offer: string;
  checking: boolean;
  separator?: boolean;
  regionClassName?: string;
}) {
  const notes = useQuery(releaseNotesQuery(offer));
  const readAt = Math.max(notes.dataUpdatedAt, notes.errorUpdatedAt);
  const early = useRef<number | null>(null);
  if (checking) early.current = readAt;
  if (notes.data?.releases.length === 0) return null;
  return (
    <div data-slot="release-notes" className="flex min-w-0 flex-col gap-4">
      {separator ? <Separator /> : null}
      <Body
        notes={notes}
        fetching={checking || readAt === early.current}
        height={regionClassName}
      />
    </div>
  );
}
