// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import {
  CircleCheck,
  CircleMinus,
  CircleX,
  Clock,
  SearchCheck,
  TriangleAlert,
  Wrench,
} from "lucide-react";
import type { ComponentProps, ComponentType } from "react";

import { Spinner } from "@/components/ui/spinner";

// The words of the codes of an update, as text keys of the updateprogress namespace (the UI spec's "Rows", "Row notes"
// and "Why a part failed"; D-47). The codes are the contract of internal/rollout/contract.go, and a neighbouring version
// may add to them: one without words gets the last row of its table, never the code and never a key. No sentence stands
// here.

const KEY = "updateprogress";

function keyOf(group: string, known: ReadonlySet<string>, code: string, other = "other"): string {
  return `${KEY}.${group}.${known.has(code) ? code : other}`;
}

const RUN_STATES = new Set([
  "server",
  "running",
  "halted",
  "done",
  "ended",
  "failed",
  "superseded",
]);
const KINDS = new Set(["proxy", "keepalived", "agent"]);
const NOTES = new Set(["waiting_standby", "waiting_reconnect", "rolling_back"]);
const SKIPPED = new Set(["offline", "unreachable", "auto_off", "after_failure", "busy", "removed"]);
const MANUAL = new Set(["version_window", "too_old", "self_update_off", "not_allowed"]);
const FAILED = new Set([
  "not_started",
  "not_connected",
  "wrong_version",
  "not_ready",
  "not_finished",
  "no_standby",
  "holder_unsettled",
  "scanner_differs",
  "image_unavailable",
  "write_failed",
  "timeout",
]);
const ROLLBACKS = new Set(["done", "unchanged", "not_done", "unknown"]);

// The sentence of the run's state. The states running and done have other sentences too, by what the rows say.
export const runKey = (state: string) => keyOf("run", RUN_STATES, state, "unknown");

// Which version a row shows: the one it had, both, the one it has now, the one it had where it is known to run it
// again, or none.
export type VersionRule = "from" | "change" | "to" | "kept" | "none";

export interface RowLook {
  // The state's word.
  key: string;
  icon: ComponentType<ComponentProps<"svg">>;
  // The colour of the icon. The word and the icon's shape say the state without it.
  tone: string;
  version: VersionRule;
}

const look = (state: string, icon: RowLook["icon"], version: VersionRule, tone = ""): RowLook => ({
  key: `${KEY}.state.${state}`,
  icon,
  version,
  tone,
});

// A Map, so that no name an object has by itself passes for a state.
const ROW_LOOKS = new Map<string, RowLook>([
  ["queued", look("queued", Clock, "from", "text-muted-foreground")],
  ["updating", look("updating", Spinner, "change")],
  ["verifying", look("verifying", SearchCheck, "change")],
  ["done", look("done", CircleCheck, "to", "text-muted-foreground")],
  ["failed", look("failed", CircleX, "kept", "text-status-offline-text")],
  ["skipped", look("skipped", CircleMinus, "from", "text-muted-foreground")],
  ["manual", look("manual", Wrench, "from", "text-status-warning-text")],
  // No word of the server: the page's own for a row that a closed update left queued.
  ["notUpdated", look("notUpdated", CircleMinus, "from", "text-muted-foreground")],
]);
const UNKNOWN_LOOK = look("unknown", TriangleAlert, "none", "text-muted-foreground");

export const rowLook = (state: string): RowLook => ROW_LOOKS.get(state) ?? UNKNOWN_LOOK;

// How a row is named. It names {{node}}.
export const nameKey = (kind: string) => keyOf("name", KINDS, kind);

// More about a row that is under way, or null: a note without words is not told. rolling_back names {{from}}.
export const noteKey = (note: string) => (NOTES.has(note) ? `${KEY}.note.${note}` : null);

// Why a row was skipped. released is whether the update was closed so that nothing is held any more: then a part
// skipped after a failure does not stay on its old version. The other sentences about it name {{from}}, and the one of
// an agent says how to update it by hand: TierPlan has a button for agents only, and only while the environment's
// automatic updates are off, which they were not when the update took the agent.
export const skippedKey = (reason: string, released: boolean, kind = "") => {
  if (reason !== "after_failure") return keyOf("skipped", SKIPPED, reason);
  if (released) return `${KEY}.skipped.afterFailureReleased`;
  return `${KEY}.skipped.${kind === "agent" ? "afterFailureAgent" : "after_failure"}`;
};

export const manualKey = (reason: string) => keyOf("manual", MANUAL, reason);

export const failedKey = (reason: string) => keyOf("reason", FAILED, reason);

// What became of a failed row, from the server's word alone and never from the reason. done names {{from}}.
export const rollbackKey = (rollback: string) => keyOf("rollback", ROLLBACKS, rollback, "unknown");
