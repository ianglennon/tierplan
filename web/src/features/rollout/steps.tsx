// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { ChevronDown, ChevronRight } from "lucide-react";
import { useState } from "react";

import type { RolloutRow, RolloutRun } from "@/api/rollout";
import { CopyableCode } from "@/components/copyable-code";
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import { useServerResult } from "@/features/rollout/summary";
import { isClosed } from "@/features/rollout/watch";
import {
  failedKey,
  manualKey,
  nameKey,
  noteKey,
  rowLook,
  skippedKey,
  type VersionRule,
} from "@/features/rollout/words";
import { outcomeKind } from "@/features/settings/update-words";
import { useT } from "@/i18n/use-t";
import { usePauseState } from "@/lib/updating";
import { cn } from "@/lib/utils";

const KEY = "updateprogress";

// The groups below are made from the rows in the order they came: nothing is put in another order. Rows that were added
// while the update ran stand behind the others, so an environment's rows need not be next to each other.

interface Command {
  code: string;
  label: string;
}

// One line of a step: the icon, then the name, the version and the state's word, the note and the command.
function Row({
  state,
  name,
  version,
  note,
  command,
}: {
  state: string;
  name: string;
  version: string;
  note: string;
  command: Command | null;
}) {
  const t = useT();
  const { icon: Icon, key, tone } = rowLook(state);
  const strong = state === "failed" || state === "manual";
  const quiet = ["queued", "notUpdated", "skipped", "done"].includes(state);
  return (
    <li className={cn("flex min-w-0 gap-2", quiet && "text-muted-foreground")}>
      <span className="flex h-5 shrink-0 items-center">
        {/* The spinner is a status of its own by default, and here the word beside it says the state. */}
        <Icon
          role="presentation"
          aria-label={undefined}
          aria-hidden="true"
          className={cn("size-4", tone)}
        />
      </span>
      <div className="flex min-w-0 flex-1 flex-col gap-1">
        <p className="flex min-w-0 flex-wrap items-baseline gap-x-3">
          <span className="min-w-0 wrap-anywhere">{name}</span>
          {version ? (
            <span className="min-w-0 text-muted-foreground wrap-anywhere">{version}</span>
          ) : null}
          <span className={cn(strong && "font-semibold")}>{t(key)}</span>
        </p>
        {note ? <p className="text-xs text-muted-foreground wrap-anywhere">{note}</p> : null}
        {command ? (
          <div className="min-w-0">
            <CopyableCode code={command.code} label={command.label} />
          </div>
        ) : null}
      </div>
    </li>
  );
}

// Which version a row shows, from what it recorded itself. A row that recorded none shows none.
function versionOf(
  t: ReturnType<typeof useT>,
  rule: VersionRule,
  row: { fromVersion: string; toVersion: string; rollback: string },
): string {
  switch (rule) {
    case "from":
      return row.fromVersion;
    case "to":
      return row.toVersion;
    case "change":
      return row.fromVersion && row.toVersion
        ? t(`${KEY}.version.change`, { from: row.fromVersion, to: row.toVersion })
        : "";
    case "kept":
      // The old version runs only where the server says so.
      return row.rollback === "done" || row.rollback === "unchanged" ? row.fromVersion : "";
    default:
      return "";
  }
}

// released is whether the update was closed so that it holds nothing any more.
function noteOf(t: ReturnType<typeof useT>, row: RolloutRow, released: boolean): string {
  switch (row.state) {
    case "queued":
    case "updating":
    case "verifying": {
      const key = noteKey(row.note);
      if (!key || (row.note === "rolling_back" && !row.fromVersion)) return "";
      return t(key, { from: row.fromVersion });
    }
    case "done":
      if (row.kind !== "agent") return "";
      return t(`${KEY}.note.${row.scanner ? "scannerPinned" : "scannerNone"}`);
    case "skipped":
      // Without the version it would stay on, only that it was skipped is said.
      return t(skippedKey(row.reason, released || !row.fromVersion, row.kind), {
        from: row.fromVersion,
      });
    case "manual":
      return t(manualKey(row.reason));
    case "failed":
      return t(failedKey(row.reason));
    default:
      return "";
  }
}

function ComponentRow({ row, released }: { row: RolloutRow; released: boolean }) {
  const t = useT();
  // A row that stands for a whole environment names no node.
  const node = row.node || row.environment;
  const name = t(nameKey(row.kind), { node });
  const label = `${KEY}.command.${row.state === "failed" ? "rollback" : "update"}`;
  return (
    <Row
      state={row.state}
      name={name}
      version={versionOf(t, rowLook(row.state).version, row)}
      note={noteOf(t, row, released)}
      // A command is shown exactly when the server sent one; the page builds none.
      command={
        row.command
          ? { code: row.command, label: t(label, { name, environment: row.environment }) }
          : null
      }
    />
  );
}

interface Environment {
  id: string;
  name: string;
  rows: RolloutRow[];
}

function environmentsOf(rows: RolloutRow[]): Environment[] {
  const found = new Map<string, Environment>();
  for (const row of rows) {
    const environment = found.get(row.environmentId);
    if (environment) environment.rows.push(row);
    else {
      found.set(row.environmentId, {
        id: row.environmentId,
        name: row.environment,
        rows: [row],
      });
    }
  }
  return [...found.values()];
}

// What step 2 updates. The environment that serves TierPlan is the last of that step; the agents of step 3 go by name.
const isService = (row: RolloutRow) => row.kind === "proxy" || row.kind === "keepalived";

// The word of an environment is the first of these that any of its rows has. A state without words stands behind those
// that need a look.
const PRECEDENCE = [
  "failed",
  "updating",
  "verifying",
  "manual",
  "",
  "queued",
  "notUpdated",
  "skipped",
  "done",
];
const NEEDS_A_LOOK = new Set(["failed", "updating", "verifying", "manual", ""]);
const KNOWN = new Set(PRECEDENCE);

function wordOf(rows: RolloutRow[]): string {
  const states = new Set(rows.map((row) => (KNOWN.has(row.state) ? row.state : "")));
  return PRECEDENCE.find((state) => states.has(state)) ?? "";
}

function EnvironmentRows({
  environment,
  released,
  choice,
  openByDefault,
  onChoose,
}: {
  environment: Environment;
  released: boolean;
  // What a person chose by hand, which holds over every new answer.
  choice: boolean | undefined;
  openByDefault: boolean;
  onChoose: (open: boolean) => void;
}) {
  const t = useT();
  const { rows } = environment;
  const word = wordOf(rows);
  const open = choice ?? (openByDefault || NEEDS_A_LOOK.has(word));
  const count = (state: string) => rows.filter((row) => row.state === state).length;
  const counts = [
    t(`${KEY}.environment.done`, { done: count("done"), total: rows.length }),
    ...["failed", "skipped", "manual"].flatMap((state) => {
      const n = count(state);
      return n > 0 ? [t(`${KEY}.environment.${state}`, { count: n })] : [];
    }),
  ].join(", ");
  const Chevron = open ? ChevronDown : ChevronRight;
  return (
    <Collapsible open={open} onOpenChange={onChoose} className="flex min-w-0 flex-col gap-1">
      <h4 className="min-w-0">
        <CollapsibleTrigger className="flex w-full min-w-0 items-start gap-2 rounded-sm text-left focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none max-md:min-h-11">
          <span className="flex h-5 shrink-0 items-center">
            <Chevron aria-hidden="true" className="size-4 text-muted-foreground" />
          </span>
          <span className="flex min-w-0 flex-1 flex-wrap items-baseline gap-x-3">
            <span className="min-w-0 font-semibold wrap-anywhere">{environment.name}</span>
            <span className="text-muted-foreground">
              {t(`${KEY}.environment.told`, { state: t(rowLook(word).key), counts })}
            </span>
          </span>
        </CollapsibleTrigger>
      </h4>
      {rows.some((row) => row.servesTierplan && isService(row)) ? (
        <p className="pl-6 text-muted-foreground">{t(`${KEY}.environment.servesTierplan`)}</p>
      ) : null}
      <CollapsibleContent>
        <ul className="flex min-w-0 flex-col gap-3 pt-3 pl-6">
          {rows.map((row) => (
            <ComponentRow key={row.id} row={row} released={released} />
          ))}
        </ul>
      </CollapsibleContent>
    </Collapsible>
  );
}

// The states of a run that goes on.
const OPEN_RUNS = new Set(["server", "running", "halted"]);

// Whether a row was worked on. One that was left alone from the start was not, and one that was skipped after it failed
// was.
const begun = (row: RolloutRow) =>
  ["updating", "verifying", "done", "failed"].includes(row.state) ||
  (row.state === "skipped" && row.reason === "after_failure");

// Where a step stands, from its rows and whether the run goes on.
function statusOf(run: string, rows: RolloutRow[]): string {
  if (rows.length === 0) return "nothing";
  const some = (...wanted: string[]) => rows.some((row) => wanted.includes(row.state));
  const every = (...wanted: string[]) => rows.every((row) => wanted.includes(row.state));
  const goesOn = OPEN_RUNS.has(run);
  if (run === "halted" && some("failed")) return "stopped";
  if (some("queued") && !rows.some(begun)) return "notStarted";
  if (every("done", "skipped", "failed", "manual") && !(goesOn && some("failed"))) {
    return every("done") ? "done" : "doneSome";
  }
  return goesOn ? "inProgress" : "doneSome";
}

function Step({
  number,
  title,
  status,
  children,
}: {
  number: number;
  title: string;
  status: string;
  children?: React.ReactNode;
}) {
  const t = useT();
  const id = `update-step-${number}`;
  return (
    <section aria-labelledby={id} className="flex min-w-0 flex-col gap-4">
      <div className="flex flex-col gap-1">
        <h3 id={id} className="font-semibold">
          {t(`${KEY}.step.${title}`)}
        </h3>
        <p className="text-muted-foreground">{t(`${KEY}.status.${status}`)}</p>
      </div>
      {children}
    </section>
  );
}

// The server's own step has no row of its own in the answer: it is drawn from the run's state.
function ServerStep({ run }: { run: RolloutRun }) {
  const t = useT();
  const { paused, current } = usePauseState();
  const last = useServerResult(run);
  let state = "done";
  let status = "done";
  if (run.state === "server") {
    // The new version answers and holds changes while it is checked.
    state = paused && current?.version === run.to ? "verifying" : "updating";
    status = "inProgress";
  } else if (run.state === "failed") {
    state = "failed";
    status = "stopped";
  } else if (!["running", "halted", "done", "ended", "superseded"].includes(run.state)) {
    state = "";
    status = "inProgress";
  }
  const kind = last ? outcomeKind(last) : undefined;
  const version = versionOf(t, rowLook(state).version, {
    fromVersion: run.from,
    toVersion: run.to,
    rollback: kind === "rolledBack" || kind === "unchanged" ? "done" : "",
  });
  return (
    <Step number={1} title="one" status={status}>
      <ul className="flex min-w-0 flex-col gap-3">
        <Row
          state={state}
          name={t(`${KEY}.name.server`)}
          version={version}
          note=""
          command={null}
        />
      </ul>
    </Step>
  );
}

// The rows of steps 2 and 3. A kind that this page does not know is listed with the agents.
function byStep(rows: RolloutRow[]) {
  const services = rows.filter(isService);
  const agents = rows.filter((row) => !isService(row));
  return { services, agents };
}

const UNDER_WAY = new Set(["updating", "verifying"]);

// The step that the update is at, with its title and where it stands.
export function currentStep(run: RolloutRun, rows: RolloutRow[]) {
  const { services, agents } = byStep(rows);
  let [number, title, list] = [3, "three", agents];
  if (run.state === "server") [number, title, list] = [1, "one", []];
  else if (
    !agents.some((row) => UNDER_WAY.has(row.state)) &&
    services.some((row) => row.state === "queued" || UNDER_WAY.has(row.state))
  ) {
    [number, title, list] = [2, "two", services];
  }
  const status = number === 1 ? "inProgress" : statusOf(run.state, list);
  return { number, title: `${KEY}.step.${title}`, status: `${KEY}.status.${status}` };
}

// The rows as they are drawn. A closed update takes none of those that it left queued, so they are not in a queue. They
// were not updated by it, whatever became of them since.
function drawn(run: RolloutRun, rows: RolloutRow[]): RolloutRow[] {
  if (!isClosed(run.state)) return rows;
  return rows.map((row) => (row.state === "queued" ? { ...row, state: "notUpdated" } : row));
}

// The three steps of an update: TierPlan, then the proxies and virtual IPs, then the agents with their scanner.
export function Steps({ run, rows }: { run: RolloutRun; rows: RolloutRow[] }) {
  const [choices, setChoices] = useState<ReadonlyMap<string, boolean>>(new Map());
  const released = run.state === "ended" || run.state === "superseded";
  const { services, agents } = byStep(rows);

  const step = (number: number, title: string, list: RolloutRow[]) => {
    const environments = environmentsOf(drawn(run, list));
    return (
      <Step number={number} title={title} status={statusOf(run.state, list)}>
        {environments.length > 0 ? (
          <div className="flex min-w-0 flex-col gap-4">
            {environments.map((environment) => {
              const key = `${number}:${environment.id}`;
              // The proxy rows stand before the virtual IP rows.
              const ordered = [
                ...environment.rows.filter((row) => row.kind !== "keepalived"),
                ...environment.rows.filter((row) => row.kind === "keepalived"),
              ];
              return (
                <EnvironmentRows
                  key={key}
                  environment={{ ...environment, rows: ordered }}
                  released={released}
                  choice={choices.get(key)}
                  openByDefault={environments.length <= 3}
                  onChoose={(open) => setChoices((was) => new Map(was).set(key, open))}
                />
              );
            })}
          </div>
        ) : null}
      </Step>
    );
  };

  return (
    <>
      <ServerStep run={run} />
      {step(2, "two", services)}
      {step(3, "three", agents)}
    </>
  );
}
