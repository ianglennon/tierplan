// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useRef } from "react";

import { checkReleases, type ReleaseState, releasesQuery } from "@/api/releases";
import { RelativeTime } from "@/components/relative-time";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { Spinner } from "@/components/ui/spinner";
import { usePermission } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";
import { toastError } from "@/lib/toast";

const KEY = "settings.about.updates";

interface Status {
  sentence: string;
  detail?: string;
  // The latest version, where it can be stated truthfully.
  latest?: string;
}

// statusOf picks the one sentence for what the server says. The first matching case wins. A failed
// check is never called up to date.
function statusOf(s: ReleaseState, canWrite: boolean): Status {
  if (s.unavailableReason !== "") {
    const why = s.unavailableReason === "other_source" ? "otherSource" : "notRelease";
    return { sentence: "unavailable", detail: why };
  }
  if (!s.lastCheckAt) {
    if (s.checking) return { sentence: "checking" };
    return { sentence: "neverChecked", detail: canWrite ? "neverChecked" : "neverCheckedReadOnly" };
  }
  if (s.offer) return { sentence: "available", latest: s.offer.version };
  if (s.lastErrorCode !== "") {
    return { sentence: s.lastOkAt ? "upToDateBefore" : "neverSucceeded" };
  }
  return { sentence: "upToDate", latest: s.running };
}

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

function Answer({ state }: { state: ReleaseState }) {
  const t = useT();
  const canWrite = usePermission("settings.write");
  const status = statusOf(state, canWrite);
  // A build that never checks has nothing to show but what runs.
  const checks = state.unavailableReason === "";
  return (
    <>
      <div className="flex flex-col gap-1">
        <p className="font-semibold">
          {t(`${KEY}.sentence.${status.sentence}`, { version: status.latest })}
        </p>
        {status.detail ? (
          <p className="text-muted-foreground">{t(`${KEY}.detail.${status.detail}`)}</p>
        ) : null}
      </div>
      <dl className="grid max-w-xl grid-cols-[8rem_1fr] gap-x-4 gap-y-2">
        <dt className="text-muted-foreground">{t(`${KEY}.running`)}</dt>
        <dd className="min-w-0 break-words">{state.running}</dd>
        {status.latest ? (
          <>
            <dt className="text-muted-foreground">{t(`${KEY}.latest`)}</dt>
            <dd className="min-w-0 break-words">{status.latest}</dd>
          </>
        ) : null}
        {checks ? (
          <>
            <dt className="text-muted-foreground">{t(`${KEY}.lastChecked`)}</dt>
            <dd>
              {state.lastCheckAt ? <RelativeTime value={state.lastCheckAt} /> : t(`${KEY}.never`)}
            </dd>
          </>
        ) : null}
      </dl>
      {checks && canWrite ? (
        <div className="flex flex-wrap gap-2">
          <CheckNow checking={state.checking} />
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
      <Alert variant="destructive">
        <AlertDescription className="flex flex-wrap items-center gap-3">
          <span>{t(`${KEY}.loadFailed`)}</span>
          <Button
            type="button"
            variant="outline"
            size="sm"
            className="max-md:min-h-11"
            disabled={releases.isFetching}
            onClick={() => void releases.refetch()}
          >
            {t(`${KEY}.retry`)}
          </Button>
        </AlertDescription>
      </Alert>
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

// The "TierPlan updates" section of Settings > About (REL-04, D-22): whether a newer TierPlan is on
// offer, and Check now for those who may change settings (D-25). The heading and the description
// depend on no request, so a hash link lands on them on first paint.
export function TierPlanUpdates() {
  const t = useT();
  return (
    <section
      id="tierplan-updates"
      aria-labelledby="tierplan-updates-heading"
      className="flex min-w-0 scroll-mt-4 flex-col gap-4 text-sm"
    >
      <div className="flex flex-col gap-1">
        <h2 id="tierplan-updates-heading" className="text-base font-semibold">
          {t(`${KEY}.heading`)}
        </h2>
        <p className="text-xs text-muted-foreground">{t(`${KEY}.description`)}</p>
      </div>
      <Body />
    </section>
  );
}
