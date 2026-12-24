// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useRouter } from "@tanstack/react-router";
import { type ReactNode, type RefObject, useEffect, useRef } from "react";

import { checkReleases, type ReleaseState, releasesQuery } from "@/api/releases";
import { RelativeTime } from "@/components/relative-time";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { Spinner } from "@/components/ui/spinner";
import { rich } from "@/features/https/sentence";
import { LoadFailed, linkClass } from "@/features/settings/about-shared";
import { type ReleaseStatus, releaseStatus } from "@/features/settings/release-status";
import { usePermission } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";
import { toastError } from "@/lib/toast";
import { cn } from "@/lib/utils";

declare const __TIERPLAN_SOURCE_URL__: string;

const KEY = "settings.about.updates";
// The section's id, which the bell's link names in the address.
const ANCHOR = "tierplan-updates";

// How to upgrade, on the main branch, which holds the docs of what is released. It is built from the
// build's own source URL and a fixed path, never from anything the server sends.
const UPGRADE_DOCS = `${__TIERPLAN_SOURCE_URL__}/blob/main/docs/upgrade.md`;

function CheckNow({ checking }: { checking: boolean }) {
  const t = useT();
  const client = useQueryClient();
  // Set at the press itself: the mutation's own pending flag reaches the button one render later,
  // and a double click must send one request.
  const sending = useRef(false);
  const check = useMutation({
    mutationFn: checkReleases,
    onSuccess: async (result) => {
      if (result.kind === "ok") {
        // A read sent before the check started must not overwrite this answer.
        await client.cancelQueries({ queryKey: releasesQuery.queryKey });
        client.setQueryData(releasesQuery.queryKey, result.state);
        return;
      }
      toastError(t(`${KEY}.checkFailed`));
      await client.invalidateQueries({ queryKey: releasesQuery.queryKey });
    },
    onSettled: () => {
      sending.current = false;
    },
  });
  const busy = check.isPending || checking;
  const press = () => {
    if (busy || sending.current) return;
    sending.current = true;
    check.mutate();
  };
  // aria-disabled, not disabled, so the button keeps the focus through the check.
  return (
    <Button
      type="button"
      variant="outline"
      className="h-11 md:h-8"
      aria-disabled={busy || undefined}
      onClick={press}
    >
      {busy ? <Spinner aria-hidden="true" /> : null}
      {busy ? t(`${KEY}.checkingButton`) : t(`${KEY}.checkNow`)}
    </Button>
  );
}

// The muted line under the sentence. A skip names who and when.
function Detail({ detail }: { detail: NonNullable<ReleaseStatus["detail"]> }) {
  const t = useT();
  const values =
    detail.at === undefined
      ? (detail.values ?? {})
      : {
          user: <span>{detail.values?.user}</span>,
          time: <RelativeTime value={detail.at} />,
        };
  return <p className="break-words text-muted-foreground">{rich(t, detail.key, values)}</p>;
}

// The line of a failed check: quiet, with no alert, however long it goes on (D-23).
function Failed({ failed }: { failed: NonNullable<ReleaseStatus["failed"]> }) {
  const t = useT();
  const reason = <span>{t(failed.reason.key)}</span>;
  const values: Parameters<typeof rich>[2] =
    failed.lastOkAt === null
      ? { reason }
      : { reason, time: <RelativeTime value={failed.lastOkAt} /> };
  return <p className="break-words">{rich(t, failed.key, values)}</p>;
}

function Fact({ name, children }: { name: string; children: ReactNode }) {
  const t = useT();
  return (
    <>
      <dt className="text-muted-foreground">{t(`${KEY}.${name}`)}</dt>
      <dd className="min-w-0 break-words">{children}</dd>
    </>
  );
}

// What releaseStatus returned, drawn. Which row it is was decided there.
function Answer({ state }: { state: ReleaseState }) {
  const t = useT();
  const canWrite = usePermission("settings.write");
  const status = releaseStatus(state, canWrite);
  const { facts, failed, notOffered, actions } = status;
  return (
    <>
      <div className="flex flex-col gap-1">
        <p className="font-semibold">{t(status.sentence.key, status.sentence.values)}</p>
        {status.detail ? <Detail detail={status.detail} /> : null}
      </div>
      <dl className="grid max-w-xl grid-cols-[8rem_1fr] gap-x-4 gap-y-2">
        <Fact name="running">{facts.running}</Fact>
        {facts.latest === null ? null : <Fact name="latest">{facts.latest}</Fact>}
        {facts.lastChecked === null ? null : (
          <Fact name="lastChecked">
            {facts.lastChecked.at === null ? (
              t(`${KEY}.never`)
            ) : (
              <RelativeTime value={facts.lastChecked.at} />
            )}
          </Fact>
        )}
      </dl>
      {failed || notOffered ? (
        <div className="flex flex-col gap-1 text-muted-foreground">
          {failed ? <Failed failed={failed} /> : null}
          {notOffered ? (
            <p className="break-words">{t(notOffered.key, notOffered.values)}</p>
          ) : null}
        </div>
      ) : null}
      {actions.checkNow || actions.upgrade ? (
        <div className="flex flex-wrap items-center gap-2">
          {actions.checkNow ? <CheckNow checking={state.checking} /> : null}
          {actions.skip === null ? null : (
            <Button key="skip" type="button" variant="outline" className="h-11 md:h-8">
              {t(`${KEY}.skip`)}
            </Button>
          )}
          {actions.undo === null ? null : (
            <Button
              key="undo"
              type="button"
              variant="outline"
              className="h-11 md:h-8"
              aria-label={t(`${KEY}.undoAria`, { version: actions.undo })}
            >
              {t(`${KEY}.undo`)}
            </Button>
          )}
          {actions.upgrade ? (
            <a
              href={UPGRADE_DOCS}
              target="_blank"
              rel="noopener noreferrer"
              aria-label={t(`${KEY}.howToUpgradeAria`)}
              className={cn(linkClass, "inline-flex h-11 items-center md:h-8")}
            >
              {t(`${KEY}.howToUpgrade`)}
            </a>
          ) : null}
        </div>
      ) : null}
    </>
  );
}

function Body() {
  const t = useT();
  const releases = useQuery(releasesQuery);
  // A later read that fails keeps the last answer on the page.
  if (releases.data) return <Answer state={releases.data} />;
  if (releases.isError) {
    return (
      <LoadFailed
        message={t(`${KEY}.loadFailed`)}
        retry={t(`${KEY}.retry`)}
        busy={releases.isFetching}
        onRetry={() => void releases.refetch()}
        buttonClassName="max-md:min-h-11"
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
    </div>
  );
}

// A person who arrives at #tierplan-updates, from the bell or a link, is put on this section: it
// comes into view and its heading takes the focus. The router tells of every navigation that ended,
// one to the same address again included. Outside a router there is no address to arrive by.
function useArrival(
  section: RefObject<HTMLElement | null>,
  heading: RefObject<HTMLHeadingElement | null>,
) {
  const router = useRouter({ warn: false });
  useEffect(() => {
    if (!router) return;
    const arrive = () => {
      if (router.state.location.hash !== ANCHOR) return;
      section.current?.scrollIntoView({ block: "start" });
      heading.current?.focus({ preventScroll: true });
    };
    arrive();
    return router.subscribe("onResolved", arrive);
  }, [router, section, heading]);
}

// The "TierPlan updates" section of Settings > About (REL-04, D-22): whether a newer TierPlan is on
// offer, and what an instance admin can do about it (D-25). The heading and the description depend
// on no request, so a hash link lands on them on first paint.
export function TierPlanUpdates() {
  const t = useT();
  const canWrite = usePermission("settings.write");
  const section = useRef<HTMLElement>(null);
  const heading = useRef<HTMLHeadingElement>(null);
  useArrival(section, heading);
  return (
    <section
      ref={section}
      id="tierplan-updates"
      aria-labelledby="tierplan-updates-heading"
      className="flex min-w-0 scroll-mt-4 flex-col gap-4 text-sm"
    >
      <div className="flex flex-col gap-1">
        <h2
          ref={heading}
          id="tierplan-updates-heading"
          tabIndex={-1}
          className="rounded-sm text-base font-semibold focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
        >
          {t(`${KEY}.heading`)}
        </h2>
        <p className="text-xs text-muted-foreground">{t(`${KEY}.description`)}</p>
        {canWrite ? null : (
          <p className="text-muted-foreground">{t("settings.general.readOnly")}</p>
        )}
      </div>
      <Body />
    </section>
  );
}
