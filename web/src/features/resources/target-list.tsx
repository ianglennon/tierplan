// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { TruncatedText } from "@/features/resources/resource-table";
import { useT } from "@/i18n/use-t";
import { cn } from "@/lib/utils";

// One line of the list: a container (or volume) a dialog is about to act on.
export interface TargetRow {
  name: string;
  // Every name of the target, each on its own line in place of name.
  names?: readonly string[];
  // A second line under the name: "Stack shop · Exited (137) 2 hours ago".
  detail?: string;
  node?: string;
  // "Task of service web", "Part of project shop", "Not running, skipped".
  note?: string;
  // Not acted on: shown muted.
  skipped?: boolean;
}

interface TargetListProps {
  rows: readonly TargetRow[];
  // On a swarm the list says which node each one is on.
  swarm: boolean;
  // The column header of the first column; "Container" unless told.
  label?: string;
  // The headers of the second column (shown on a swarm) and the third: "Node" and "Note"
  // unless told, so a list of tasks can say Service and What happens.
  nodeLabel?: string;
  noteLabel?: string;
  // Under 768px there is one column: the node and the note stand under the name, and a long
  // name breaks instead of being cut.
  stacked?: boolean;
  // Set for each list of a dialog that shows two: 160px high in place of 240px.
  short?: boolean;
}

// TargetList is the table inside a confirmation dialog that names everything the
// action will touch: Container, Node (swarm only) and Note, or the headers it is told. It scrolls inside a
// 240px maximum, or 160px when short; a long name is cut with an ellipsis and whole in a tooltip.
// Names are Docker's, so they are text only.
export function TargetList({
  rows,
  swarm,
  label,
  nodeLabel,
  noteLabel,
  stacked = false,
  short = false,
}: TargetListProps) {
  const t = useT();
  // What the second and third columns take when the list is stacked, and what stands under
  // the name in their place.
  const column = stacked && "max-md:hidden";
  const under = "block font-sans text-xs text-muted-foreground wrap-anywhere md:hidden";
  // A name with a digest is always cut: broken, its 71 characters would take over the list.
  const nameLine = (name: string, key?: number) => (
    <TruncatedText
      key={key}
      mono
      className={cn(
        "max-w-56",
        stacked &&
          !name.includes("@sha256:") &&
          "max-md:max-w-none max-md:overflow-visible max-md:break-all max-md:whitespace-normal",
      )}
    >
      {name}
    </TruncatedText>
  );
  return (
    <div
      data-slot="target-list"
      className={cn(
        "overflow-y-auto rounded-lg ring-1 ring-foreground/10",
        short ? "max-h-40" : "max-h-60",
      )}
    >
      <table className="w-full text-sm">
        <thead className="sticky top-0 bg-muted text-xs text-muted-foreground">
          <tr>
            <th scope="col" className="px-2 py-1 text-start font-semibold">
              {label ?? t("actions.targets.container")}
            </th>
            {swarm ? (
              <th scope="col" className={cn("px-2 py-1 text-start font-semibold", column)}>
                {nodeLabel ?? t("actions.targets.node")}
              </th>
            ) : null}
            <th scope="col" className={cn("px-2 py-1 text-start font-semibold", column)}>
              {noteLabel ?? t("actions.targets.note")}
            </th>
          </tr>
        </thead>
        <tbody>
          {rows.map((r, i) => (
            <tr
              // The same name can be on two nodes, and a list can repeat a row.
              // biome-ignore lint/suspicious/noArrayIndexKey: a static list with no identity beyond its place
              key={i}
              data-skipped={r.skipped || undefined}
              className={cn("border-t", r.skipped && "text-muted-foreground")}
            >
              <td className="px-2 py-1 font-mono text-xs">
                {r.names?.length ? r.names.map(nameLine) : nameLine(r.name)}
                {r.detail ? (
                  <span className="block max-w-56 font-sans text-xs text-muted-foreground wrap-anywhere max-md:max-w-none">
                    {r.detail}
                  </span>
                ) : null}
                {stacked && swarm && r.node ? <span className={under}>{r.node}</span> : null}
                {stacked && r.note ? <span className={under}>{r.note}</span> : null}
              </td>
              {swarm ? (
                <td className={cn("px-2 py-1", column)}>
                  <TruncatedText className="max-w-40">{r.node ?? ""}</TruncatedText>
                </td>
              ) : null}
              <td className={cn("px-2 py-1 text-xs", column)}>{r.note ?? ""}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}
