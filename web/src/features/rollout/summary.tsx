// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { CircleCheck, CircleMinus, TriangleAlert } from "lucide-react";
import type { ReactNode } from "react";

import type { Rollout, RolloutRow, RolloutRun } from "@/api/rollout";
import { selfUpdateQuery } from "@/api/selfupdate";
import { RelativeTime } from "@/components/relative-time";
import { Spinner } from "@/components/ui/spinner";
import { runKey } from "@/features/rollout/words";
import { linkClass } from "@/features/settings/about-shared";
import { dataKey, reasonKey } from "@/features/settings/update-words";
import { useT } from "@/i18n/use-t";
import { cn } from "@/lib/utils";

const KEY = "updateprogress";

// The record of the server's own update that this run followed, for a run that says it failed there. Only that record
// says why and what became of the data, so it is read only then, and never taken from another update's.
export function useServerResult(run: RolloutRun) {
  const { data } = useQuery({ ...selfUpdateQuery, enabled: run.state === "failed" });
  return data?.last?.updateId === run.updateId ? data.last : null;
}

// The rows of the proxies and agents by where they stand (the UI spec's "Summary").
function countsOf(rows: RolloutRow[]) {
  const counts = new Map<string, number>();
  for (const row of rows) counts.set(row.state, (counts.get(row.state) ?? 0) + 1);
  const of = (state: string) => counts.get(state) ?? 0;
  return {
    total: rows.length,
    done: of("done"),
    waiting: of("queued"),
    updating: of("updating"),
    verifying: of("verifying"),
    failed: of("failed"),
    skipped: of("skipped"),
    manual: of("manual"),
  };
}

interface Told {
  icon: ReactNode;
  sentence: string;
  values?: Record<string, unknown>;
  lines: { key: string; values?: Record<string, unknown> }[];
}

const line = (name: string, values?: Record<string, unknown>) => ({
  key: `${KEY}.run.${name}`,
  values,
});

// What is said of the run as a whole: the icon, the status sentence and the lines under it.
export function toldOf(run: RolloutRun, rows: RolloutRow[]): Told {
  const counts = countsOf(rows);
  const to = { to: run.to };
  const spinner = <Spinner role="presentation" aria-label={undefined} aria-hidden="true" />;
  const warning = <TriangleAlert aria-hidden="true" className="size-4 text-status-warning-text" />;
  const closed = <CircleMinus aria-hidden="true" className="size-4 text-muted-foreground" />;
  const told = { sentence: runKey(run.state), values: to };
  switch (run.state) {
    case "server":
      return { ...told, icon: spinner, lines: [line("serverNote")] };
    case "running": {
      if (counts.failed > 0) {
        return { icon: warning, sentence: `${KEY}.run.failing`, lines: [line("failingNote")] };
      }
      if (counts.updating + counts.verifying + counts.done === 0) {
        return {
          icon: spinner,
          sentence: `${KEY}.run.starting`,
          values: to,
          lines: [line("startingNote")],
        };
      }
      return { ...told, icon: spinner, lines: [line("progress", counts)] };
    }
    case "halted":
      return { ...told, icon: warning, lines: [line("haltedCounts", counts)] };
    case "done": {
      const icon = <CircleCheck aria-hidden="true" className="size-4 text-muted-foreground" />;
      if (counts.done === counts.total) return { ...told, icon, lines: [] };
      const lines = [line("doneSomeCounts", counts)];
      if (rows.some((row) => row.reason === "after_failure")) lines.push(line("afterFailure"));
      return { icon, sentence: `${KEY}.run.doneSome`, values: to, lines };
    }
    case "ended": {
      const lines = [line("endedNote")];
      if (run.endedBy) lines.unshift(line("endedBy", { name: run.endedBy }));
      return { ...told, icon: closed, lines };
    }
    case "superseded":
      return { ...told, icon: closed, lines: [line("supersededNote")] };
    case "failed":
      return { ...told, icon: warning, lines: [] };
    default:
      return { ...told, icon: warning, lines: [line("unknownNote")] };
  }
}

// Why the update failed at the server step and what became of the data, from the record of that update.
function ServerFailed({ run }: { run: RolloutRun }) {
  const t = useT();
  const last = useServerResult(run);
  const data = last ? dataKey(last) : null;
  return (
    <>
      {last ? (
        <p className="text-muted-foreground">{t(reasonKey(last.reason, last.service))}</p>
      ) : null}
      {data ? <p className="text-muted-foreground">{t(data)}</p> : null}
      <p className="text-muted-foreground">{t(`${KEY}.run.noneChanged`)}</p>
      <Link
        to="/settings/about"
        hash="last-update"
        className={cn(linkClass, "inline-flex min-h-11 items-center self-start md:min-h-0")}
      >
        {t(`${KEY}.run.viewInAbout`)}
      </Link>
    </>
  );
}

function Fact({ name, children }: { name: string; children: ReactNode }) {
  const t = useT();
  return (
    <>
      <dt className="text-muted-foreground">{t(`${KEY}.facts.${name}`)}</dt>
      <dd className="min-w-0 wrap-anywhere">{children}</dd>
    </>
  );
}

// The status sentence, at most two muted lines under it and the facts. A fact the server lacks has no row.
export function Summary({ run, rows }: { run: RolloutRun; rows: Rollout["rows"] }) {
  const t = useT();
  const told = toldOf(run, rows);
  return (
    <div data-slot="update-summary" className="flex min-w-0 flex-col gap-2">
      <p className="flex items-start gap-2 font-semibold">
        <span className="flex h-5 shrink-0 items-center">{told.icon}</span>
        <span className="min-w-0 wrap-anywhere">{t(told.sentence, told.values)}</span>
      </p>
      {told.lines.map((said) => (
        <p key={said.key} className="text-muted-foreground wrap-anywhere">
          {t(said.key, said.values)}
        </p>
      ))}
      {run.state === "failed" ? <ServerFailed run={run} /> : null}
      <dl className="grid max-w-xl grid-cols-[8rem_1fr] gap-x-4 gap-y-2">
        <Fact name="from">{run.from}</Fact>
        <Fact name="to">{run.to}</Fact>
        {run.startedBy ? <Fact name="startedBy">{run.startedBy}</Fact> : null}
        <Fact name="started">
          <RelativeTime value={run.startedAt} />
        </Fact>
        {run.endedAt ? (
          <Fact name="finished">
            <RelativeTime value={run.endedAt} />
          </Fact>
        ) : null}
      </dl>
    </div>
  );
}
