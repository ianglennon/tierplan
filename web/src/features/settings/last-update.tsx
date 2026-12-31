// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { type UseQueryResult, useQuery } from "@tanstack/react-query";
import { TriangleAlert } from "lucide-react";
import { type ReactNode, useRef } from "react";

import { type Rollout, rolloutQuery } from "@/api/rollout";
import { installQuery, type SelfUpdateInfo, selfUpdateQuery } from "@/api/selfupdate";
import { RelativeTime } from "@/components/relative-time";
import { Skeleton } from "@/components/ui/skeleton";
import { OUTCOME_LOOKS } from "@/components/update-outcome-item";
import { rich } from "@/features/https/sentence";
import {
  LoadFailed,
  linkClass,
  UNFINISHED_GUIDE,
  UpdateProgressLink,
} from "@/features/settings/about-shared";
import { WarningBox } from "@/features/settings/install-steps";
import { LastUpdateLog } from "@/features/settings/last-update-log";
import { dataKey, outcomeKey, outcomeKind, reasonKey } from "@/features/settings/update-words";
import { useArrival } from "@/features/settings/use-arrival";
import { useFocusKeeper } from "@/features/settings/use-focus-keeper";
import { usePermission } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";
import { cn } from "@/lib/utils";

const KEY = "settings.about.lastUpdate";
// The section's id, which the bell's link and the screen that waits for an update name in the
// address.
const ANCHOR = "last-update";

type Running = NonNullable<SelfUpdateInfo["inProgress"]>;
type Last = NonNullable<SelfUpdateInfo["last"]>;

function Facts({ children }: { children: ReactNode }) {
  return <dl className="grid max-w-xl grid-cols-[8rem_1fr] gap-x-4 gap-y-2">{children}</dl>;
}

function Fact({ name, children }: { name: string; children: ReactNode }) {
  const t = useT();
  return (
    <>
      <dt className="text-muted-foreground">{t(`${KEY}.${name}`)}</dt>
      <dd className="min-w-0 wrap-anywhere">{children}</dd>
    </>
  );
}

// Which update it was, who started it and when. A fact the server does not have has no row.
function Which({ update }: { update: Running | Last }) {
  return (
    <>
      <Fact name="from">{update.from}</Fact>
      <Fact name="to">{update.to}</Fact>
      {update.startedBy ? <Fact name="startedBy">{update.startedBy}</Fact> : null}
      <Fact name="started">
        <RelativeTime value={update.startedAt} />
      </Fact>
    </>
  );
}

// Where the database from before the update is, for a failed update that left the data changed or
// unsure (D-07). The server names a file only then.
function Snapshot({ last }: { last: Last }) {
  const t = useT();
  if (last.outcome !== "failed" || last.nothingChanged || last.dataRestored || !last.snapshot) {
    return null;
  }
  return (
    <p className="wrap-anywhere">
      {rich(t, `${KEY}.snapshot`, { path: `backups/${last.snapshot}` })}
    </p>
  );
}

// The service still has, or may have, the update settings of the update (D-08). Somebody else can
// have changed it since, so it is not said for certain. The sentence about a stack is for an install
// that is known to be one; until then it is a service's. The install is read as About reads it, and
// not once more because this box came.
function SettingsLeft() {
  const t = useT();
  const { data } = useQuery({ ...installQuery, refetchOnMount: false, retryOnMount: false });
  const form = data?.shape === "swarm_stack" ? "stack" : "service";
  return <WarningBox lines={[t(`${KEY}.settingsLeft.kept`), t(`${KEY}.settingsLeft.${form}`)]} />;
}

// The states of an update that have a line of their own here. A finished one has two, by its rows.
const REST_LINES = new Map([
  ["running", "running"],
  ["halted", "stopped"],
  ["ended", "ended"],
  ["superseded", "superseded"],
]);

// What is said of the proxies and agents, or null: nothing for an update that failed at the server's step or is still
// there, for one that has nothing to follow and for a state this page does not know.
function restWords(state: string, rows: Rollout["rows"]): string | null {
  if (rows.length === 0) return null;
  if (state === "done") return rows.every((row) => row.state === "done") ? "done" : "doneSome";
  return REST_LINES.get(state) ?? null;
}

// How far the update got on the proxies and agents, and the way to its progress page (D-31). Only who may open that
// page asks for it and is shown it. Without a record and after a failed read nothing is drawn.
function Rest() {
  const t = useT();
  const mayUpdate = usePermission("self_update.manage");
  const { data } = useQuery({ ...rolloutQuery, enabled: mayUpdate });
  if (!mayUpdate || !data?.run) return null;
  const words = restWords(data.run.state, data.rows);
  return (
    <>
      {words === null ? null : words === "stopped" ? (
        <p className="flex items-start gap-2 font-semibold">
          <TriangleAlert
            aria-hidden="true"
            className="mt-0.5 size-4 shrink-0 text-status-warning-text"
          />
          <span className="min-w-0 wrap-anywhere">{t(`${KEY}.rest.${words}`)}</span>
        </p>
      ) : (
        <p className="wrap-anywhere">{t(`${KEY}.rest.${words}`)}</p>
      )}
      <UpdateProgressLink label={t(`${KEY}.rest.link`)} />
    </>
  );
}

// How the last update ended: the outcome, the facts, the reason in plain words, what became of the
// data, what is left to do about it and the log of the version that failed (D-41). Only the server's two statements say anything
// of the data (D-72).
function Ended({ last }: { last: Last }) {
  const t = useT();
  const kind = outcomeKind(last);
  const [Icon, colour] = OUTCOME_LOOKS[kind];
  const data = dataKey(last);
  return (
    <>
      <p className="flex items-start gap-2 font-semibold wrap-anywhere">
        <Icon aria-hidden="true" className={cn("mt-0.5 size-4 shrink-0", colour)} />
        {t(outcomeKey(last), { from: last.from, to: last.to })}
      </p>
      <Facts>
        <Which update={last} />
        <Fact name="finished">
          <RelativeTime value={last.finishedAt} />
        </Fact>
        {kind === "updated" || last.exitCode === null ? null : (
          <Fact name="exitCode">{last.exitCode}</Fact>
        )}
      </Facts>
      {kind === "updated" ? null : <p>{t(reasonKey(last.reason, last.service))}</p>}
      {data === null ? null : <p>{t(data)}</p>}
      <Rest />
      <Snapshot last={last} />
      {last.settingsNotRestored ? <SettingsLeft /> : null}
      {kind === "failed" ? (
        <a
          href={UNFINISHED_GUIDE}
          target="_blank"
          rel="noopener noreferrer"
          className={cn(linkClass, "inline-flex min-h-11 items-center self-start md:min-h-0")}
        >
          {t("common.updating.guide")}
        </a>
      ) : null}
      {kind === "updated" ? null : (
        <LastUpdateLog
          key={last.updateId}
          updateId={last.updateId}
          to={last.to}
          hasLog={last.hasLog}
        />
      )}
    </>
  );
}

function Body({ state }: { state: UseQueryResult<SelfUpdateInfo> }) {
  const t = useT();
  // A later read that fails keeps the last answer on the page.
  if (state.data) {
    const { inProgress, last } = state.data;
    if (inProgress) {
      return (
        <>
          <p className="wrap-anywhere">{t(`${KEY}.running`, { to: inProgress.to })}</p>
          <Facts>
            <Which update={inProgress} />
          </Facts>
        </>
      );
    }
    if (last) return <Ended last={last} />;
    return <p className="text-muted-foreground">{t(`${KEY}.never`)}</p>;
  }
  // A read that is tried again is pending once more: the alert stays, with the person's focus on it,
  // until there is an answer.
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
    </div>
  );
}

// The "Last update" section of Settings > About (SELF-09; D-41, D-43): the record of the most recent
// one-click update. It is where the reload after a success lands and where the bell points. The
// section, its heading and its description depend on no request, so an address that names it lands
// on first paint, also while the state is read and when it could not be.
export function LastUpdate() {
  const t = useT();
  const section = useRef<HTMLElement>(null);
  const heading = useRef<HTMLHeadingElement>(null);
  useArrival(ANCHOR, selfUpdateQuery.queryKey, section, heading);
  const state = useQuery(selfUpdateQuery);
  // Try again and the link go away with a new answer: the heading takes the focus they had.
  const focusKeeper = useFocusKeeper(heading);
  return (
    <section
      ref={section}
      id={ANCHOR}
      aria-labelledby="last-update-heading"
      className="flex min-w-0 scroll-mt-4 flex-col gap-4 text-sm"
      {...focusKeeper}
    >
      <div className="flex flex-col gap-1">
        <h2
          ref={heading}
          id="last-update-heading"
          tabIndex={-1}
          className="rounded-sm text-base font-semibold focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
        >
          {t(`${KEY}.heading`)}
        </h2>
        <p className="text-xs text-muted-foreground">{t(`${KEY}.description`)}</p>
      </div>
      <Body state={state} />
    </section>
  );
}
