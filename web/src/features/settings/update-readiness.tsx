// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { type UseQueryResult, useQuery, useQueryClient } from "@tanstack/react-query";
import { CircleCheck, CircleQuestionMark, CircleX } from "lucide-react";
import { useEffect, useRef, useState } from "react";

import {
  HeldByUpdate,
  type ReadinessInfo,
  readinessQuery,
  SELF_UPDATE_KEY,
  type SelfUpdateInfo,
  selfUpdateQuery,
} from "@/api/selfupdate";
import { CopyableCode } from "@/components/copyable-code";
import { RelativeTime } from "@/components/relative-time";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { Spinner } from "@/components/ui/spinner";
import { rich } from "@/features/https/sentence";
import {
  buttonWord,
  type CheckLine,
  type Line,
  readinessStatus,
  restRuns,
} from "@/features/settings/readiness-status";
import { useFocusKeeper } from "@/features/settings/use-focus-keeper";
import { usePermission } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";
import { cn } from "@/lib/utils";

const KEY = "settings.about.readiness";

// A state is told in words, by the shape of its icon and by a prefix for screen readers. The colour
// is never the only sign, and a passed check is quiet (D-25).
const ICONS = {
  failed: [CircleX, "text-status-offline-text"],
  unknown: [CircleQuestionMark, "text-status-warning-text"],
  passed: [CircleCheck, "text-muted-foreground"],
} as const;

// One line of the status, with its path or folder in mono.
function Words({ line }: { line: Line }) {
  const t = useT();
  if (!line.mono) return t(line.key, line.values);
  const plain = Object.entries(line.values ?? {}).map(
    ([name, value]) => [name, <span key={name}>{value}</span>] as const,
  );
  return rich(t, line.key, { ...Object.fromEntries(plain), ...line.mono });
}

// One check, as this section and the update dialog list it.
export function Item({ check }: { check: CheckLine }) {
  const t = useT();
  const [Icon, colour] = ICONS[check.state];
  const passed = check.state === "passed";
  return (
    <li className="flex gap-2">
      <Icon aria-hidden="true" className={cn("mt-0.5 size-4 shrink-0", colour)} />
      <div className="flex min-w-0 flex-1 flex-col gap-1 wrap-anywhere">
        <p className={passed ? "text-muted-foreground" : "font-semibold"}>
          <span className="sr-only">{t(`${KEY}.prefix.${check.state}`)} </span>
          <Words line={check.sentence} />
        </p>
        {check.busy.length > 0 ? (
          <ul className="list-disc pl-5 text-muted-foreground">
            {check.busy.map((line) => (
              <li key={line.key}>
                <Words line={line} />
              </li>
            ))}
          </ul>
        ) : null}
        {check.details.map((line) => (
          <p key={line.key} className="text-muted-foreground">
            <Words line={line} />
          </p>
        ))}
        {check.command ? (
          <CopyableCode code={check.command} label={t(`${KEY}.checks.pulled.copyLabel`)} />
        ) : null}
      </div>
    </li>
  );
}

// What Check again does, and what a screen reader is told of it: once at the press and once when the
// answer is there, the same answer as before included. A read nobody pressed for is silent, and a
// failed one is left to the alert, which announces itself. It reads again what the server says about
// its own update, and starts no release check and no download (D-21).
export function useCheckAgain(
  readiness: UseQueryResult<ReadinessInfo>,
  button: SelfUpdateInfo["button"] | undefined,
) {
  const t = useT();
  const client = useQueryClient();
  const [announcement, setAnnouncement] = useState("");
  // Set at the press itself: what the query says of a read reaches the button one render later, and a
  // double click must send one request.
  const sending = useRef(false);
  // Set while the person waits for the answer to a press.
  const awaited = useRef(false);

  useEffect(() => {
    if (readiness.fetchStatus !== "idle") {
      // A read nobody pressed for makes the last announcement old: it is taken away, silently.
      if (!awaited.current) setAnnouncement("");
      return;
    }
    if (readiness.isError) setAnnouncement("");
    else if (awaited.current && readiness.data) {
      const { key, values } = readinessStatus(readiness.data, button).summary;
      setAnnouncement(t(`${KEY}.announce.checked`, { summary: t(key, values) }));
    }
    awaited.current = false;
    sending.current = false;
  });

  const press = () => {
    if (sending.current || readiness.isFetching) return;
    sending.current = true;
    awaited.current = true;
    setAnnouncement(t(`${KEY}.announce.checking`));
    void client.refetchQueries({ queryKey: SELF_UPDATE_KEY });
  };
  return { announcement, press };
}

// The state's word on the button, for this person, so that nobody is told to press a button that is
// not there: there is none either while the state is not read and after a read that failed.
export function useUpdateButton(): SelfUpdateInfo["button"] | undefined {
  const state = useQuery(selfUpdateQuery);
  const mayUpdate = usePermission("self_update.manage");
  const data = state.isError ? undefined : state.data;
  return buttonWord(restRuns(data?.progress) ? "hidden" : data?.button, mayUpdate);
}

// The "Update readiness" section of Settings > About (SELF-02; D-24): what would stop an update right
// now. It draws what readinessStatus returns. The heading and the description depend on no request,
// and its reads are its own: a failure of them hides nothing of the other sections (D-26). There is
// no button here that updates (D-09).
export function UpdateReadiness() {
  const t = useT();
  const readiness = useQuery(readinessQuery);
  const heading = useRef<HTMLHeadingElement>(null);
  const button = useUpdateButton();
  const { announcement, press } = useCheckAgain(readiness, button);
  const focusKeeper = useFocusKeeper(heading);

  // The alert takes the place of the results as long as the last read failed, so that an old Ready
  // never stands beside an error. While a read after a failure is out with nothing to show, the query
  // says that it is pending again: the alert stays. A read refused because TierPlan is being updated
  // is no failure: the banner tells why, and the last answer stays.
  const held = readiness.error instanceof HeldByUpdate;
  const broken =
    !held && (readiness.isError || (!readiness.data && readiness.errorUpdateCount > 0));
  const loading = !broken && !readiness.data;
  // The summary, the checks and the time come from one answer.
  const status = !broken && readiness.data ? readinessStatus(readiness.data, button) : null;
  const reading = readiness.isFetching;

  return (
    <section
      id="update-readiness"
      aria-labelledby="update-readiness-heading"
      className="flex min-w-0 scroll-mt-4 flex-col gap-4 text-sm"
      {...focusKeeper}
    >
      <div className="flex flex-col gap-1">
        <h2
          ref={heading}
          id="update-readiness-heading"
          tabIndex={-1}
          className="rounded-sm text-base font-semibold focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
        >
          {t(`${KEY}.heading`)}
        </h2>
        <p className="text-xs text-muted-foreground">{t(`${KEY}.description`)}</p>
      </div>
      {broken ? (
        <Alert variant="destructive">
          <AlertDescription>{t(`${KEY}.loadFailed`)}</AlertDescription>
        </Alert>
      ) : null}
      {status ? (
        <div className="flex flex-col gap-1 wrap-anywhere">
          <p className="font-semibold">
            <Words line={status.summary} />
          </p>
          {status.muted ? (
            <p className="text-muted-foreground">
              <Words line={status.muted} />
            </p>
          ) : null}
        </div>
      ) : null}
      {loading ? (
        <div aria-busy="true" className="flex max-w-xl flex-col gap-2">
          <span className="sr-only" role="status">
            {t(`${KEY}.loading`)}
          </span>
          <Skeleton className="h-5 w-2/3" />
          <Skeleton className="h-5 w-1/2" />
        </div>
      ) : null}
      <div className="flex flex-wrap items-center gap-x-4 gap-y-2">
        {/* It keeps the focus while a read is out: aria-disabled, not disabled. While it reads, its
            name is the words on it. */}
        <Button
          type="button"
          variant="outline"
          className="h-11 md:h-8"
          aria-label={reading ? undefined : t(`${KEY}.againAria`)}
          aria-disabled={reading || undefined}
          onClick={press}
        >
          {reading ? <Spinner aria-hidden="true" /> : null}
          {t(reading ? `${KEY}.checking` : `${KEY}.again`)}
        </Button>
        {status ? (
          <p className="text-muted-foreground">
            {rich(t, `${KEY}.checked`, {
              time: <RelativeTime value={new Date(readiness.dataUpdatedAt).toISOString()} />,
            })}
          </p>
        ) : null}
      </div>
      {status ? (
        <ul className="flex flex-col gap-3">
          {status.checks.map((check) => (
            <Item key={check.id} check={check} />
          ))}
        </ul>
      ) : null}
      {loading ? (
        <div aria-busy="true" className="flex max-w-xl flex-col gap-3">
          {[0, 1, 2, 3, 4].map((n) => (
            <Skeleton key={n} className="h-5 w-full" />
          ))}
        </div>
      ) : null}
      <span role="status" aria-live="polite" className="sr-only">
        {announcement}
      </span>
    </section>
  );
}
