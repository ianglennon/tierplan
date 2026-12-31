// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { TriangleAlert } from "lucide-react";

import type { RolloutRow, RolloutRun } from "@/api/rollout";
import { CopyableCode } from "@/components/copyable-code";
import { Button } from "@/components/ui/button";
import { Separator } from "@/components/ui/separator";
import { failedKey, rollbackKey } from "@/features/rollout/words";
import { linkClass } from "@/features/settings/about-shared";
import { useT } from "@/i18n/use-t";
import { cn } from "@/lib/utils";

declare const __TIERPLAN_SOURCE_URL__: string;

// The box of an update that stopped at a failure (FLEET-03; D-15, D-33, D-49; the UI spec's "The box"): what failed and
// why, what became of it and what comes next. It has no request of its own to read with: it draws the failed rows of
// the page's read.

const KEY = "updateprogress.stopped";

const STOPPED_GUIDE = `${__TIERPLAN_SOURCE_URL__}/blob/main/docs/upgrade.md#when-an-update-stops`;

// Buttons are 44px high under 768px, where they stand one under another.
const ACTION = "max-md:h-11 aria-disabled:opacity-50";

// The kinds that have words of their own. A neighbouring version may add to them (D-47).
const KINDS = new Set(["proxy", "keepalived", "agent"]);
const kindOf = (kind: string) => (KINDS.has(kind) ? kind : "other");

// The rows of one environment and one kind that failed. It is what one decision is about (D-49).
interface Part {
  key: string;
  kind: string;
  environment: string;
  rows: [RolloutRow, ...RolloutRow[]];
}

function partsOf(rows: RolloutRow[]): Part[] {
  const found = new Map<string, Part>();
  for (const row of rows) {
    if (row.state !== "failed") continue;
    const key = `${row.environmentId}:${row.kind}`;
    const part = found.get(key);
    if (part) part.rows.push(row);
    else {
      found.set(key, { key, kind: row.kind, environment: row.environment, rows: [row] });
    }
  }
  return [...found.values()];
}

const commandOf = (row: RolloutRow) => (row.rollback === "not_done" ? row.command : "");

// The rows of a part need not all say the same. Each reason is said once, with the nodes that have it.
function reasonsOf(rows: RolloutRow[]) {
  const found = new Map<string, string[]>();
  for (const row of rows) {
    const key = failedKey(row.reason);
    const nodes = found.get(key) ?? [];
    if (row.node) nodes.push(row.node);
    found.set(key, nodes);
  }
  return [...found].map(([key, nodes]) => ({ key, nodes: nodes.join(", ") }));
}

// What became of the rows, from the server's word alone: each thing that is said, once.
function outcomesOf(rows: RolloutRow[]) {
  const found = new Map<string, { rollback: string; from: string; command: string }>();
  for (const row of rows) {
    const command = commandOf(row);
    const said = { rollback: row.rollback, from: row.fromVersion, command };
    found.set(JSON.stringify(said), said);
  }
  return [...found].map(([key, said]) => ({ key, ...said }));
}

function Outcome({
  rollback,
  from,
  command,
  label,
}: {
  rollback: string;
  from: string;
  command: string;
  label: string;
}) {
  const t = useT();
  // Without the version, a sentence that names it would be broken.
  const sentence =
    rollback === "done" && !from ? t(`${KEY}.rolledBack`) : t(rollbackKey(rollback), { from });
  return (
    <>
      <p>{sentence}</p>
      {command ? (
        <div className="flex min-w-0 flex-col gap-2">
          <p>{from ? t(`${KEY}.runThis`, { from }) : t(`${KEY}.runThisNoVersion`)}</p>
          <CopyableCode code={command} label={label} />
        </div>
      ) : null}
    </>
  );
}

function FailedPart({
  part,
  heading,
  first,
  commandLabel,
  lost,
}: {
  part: Part;
  heading: string;
  // The first block's Try again is the one filled button of the page.
  first: boolean;
  commandLabel: string;
  lost: boolean;
}) {
  const t = useT();
  const id = `update-failed-${part.rows[0].id}`;
  const action = (name: string) => ({
    "aria-label": t(`${KEY}.named`, { action: t(`${KEY}.${name}`), part: heading }),
    "aria-disabled": lost || undefined,
    children: t(`${KEY}.${name}`),
  });
  return (
    <div data-slot="update-failed" className="flex min-w-0 flex-col gap-2">
      <h4 id={id} className="font-semibold wrap-anywhere">
        {heading}
      </h4>
      {reasonsOf(part.rows).map((reason) => (
        <div key={reason.key} className="flex min-w-0 flex-col gap-1">
          <p>{t(reason.key)}</p>
          {reason.nodes ? (
            <p className="wrap-anywhere">{t(`${KEY}.failedOn`, { nodes: reason.nodes })}</p>
          ) : null}
        </div>
      ))}
      {outcomesOf(part.rows).map((outcome) => (
        <Outcome
          key={outcome.key}
          rollback={outcome.rollback}
          from={outcome.from}
          command={outcome.command}
          label={commandLabel}
        />
      ))}
      <div className="flex flex-col gap-2 md:flex-row">
        <Button
          type="button"
          variant={first ? "default" : "outline"}
          className={ACTION}
          {...action("tryAgain")}
        />
        <Button type="button" variant="outline" className={ACTION} {...action("skip")} />
      </div>
    </div>
  );
}

export function StoppedBox({
  run,
  rows,
  lost,
}: {
  run: RolloutRun;
  rows: RolloutRow[];
  // There is no answer: what is shown is old, and nothing is decided on it.
  lost: boolean;
}) {
  const t = useT();
  if (run.state !== "halted") return null;
  const parts = partsOf(rows);
  // Two parts of one environment that both have a command are told apart by their kind.
  const commanded = parts.filter((part) => part.rows.some(commandOf));
  const commandLabel = (part: Part) => {
    const shared = commanded.filter((other) => other.environment === part.environment).length > 1;
    return shared
      ? t(`${KEY}.copyOf.${kindOf(part.kind)}`, { environment: part.environment })
      : t(`${KEY}.copy`, { environment: part.environment });
  };
  return (
    <section
      aria-labelledby="update-stopped-heading"
      className="flex min-w-0 flex-col gap-4 rounded-md border p-4"
    >
      <h3 id="update-stopped-heading" className="flex items-center gap-2 font-semibold">
        <TriangleAlert aria-hidden="true" className="size-4 shrink-0 text-status-warning-text" />
        {t(`${KEY}.title`)}
      </h3>
      {parts.map((part, index) => (
        <div key={part.key} className="flex min-w-0 flex-col gap-4">
          {index > 0 ? <Separator /> : null}
          <FailedPart
            part={part}
            heading={t(`${KEY}.heading.${kindOf(part.kind)}`, { environment: part.environment })}
            first={index === 0}
            commandLabel={commandLabel(part)}
            lost={lost}
          />
        </div>
      ))}
      <p>{t(`${KEY}.held`)}</p>
      {parts.length > 1 ? <p>{t(`${KEY}.more`)}</p> : null}
      <Button
        type="button"
        variant="outline"
        className={cn(ACTION, "md:self-start")}
        aria-disabled={lost || undefined}
      >
        {t(`${KEY}.end`)}
      </Button>
      <a
        href={STOPPED_GUIDE}
        target="_blank"
        rel="noopener noreferrer"
        className={cn(linkClass, "inline-flex min-h-11 items-center self-start md:min-h-0")}
      >
        {t(`${KEY}.guide`)}
        <span className="sr-only"> {t(`${KEY}.newTab`)}</span>
      </a>
    </section>
  );
}
