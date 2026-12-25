// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import type { ReleaseState } from "@/api/releases";

// The state table of Settings > About, "TierPlan updates" (50-UI-SPEC; D-22 to D-25, D-29). Rows 3
// to 12 share one spot on the page, so they are chosen here and nowhere else: the section draws what
// releaseStatus returns. Rows 1 and 2, loading and a failed read, have no state to choose from.

const KEY = "settings.about.updates";

export type ReleaseRow =
  | "unavailable" // row 3
  | "off" // row 4
  | "firstCheck" // row 5
  | "neverChecked" // row 6
  | "skipped" // row 7
  | "available" // row 8
  | "neverSucceeded" // row 9
  | "noneOffered" // row 10
  | "failedBefore" // row 11
  | "upToDate"; // row 12

export interface Line {
  key: string;
  values?: Record<string, string>;
}

export interface ReleaseStatus {
  row: ReleaseRow;
  sentence: Line;
  // at is the time of the skip, for the {{time}} of its sentence.
  detail: (Line & { at?: string }) | null;
  facts: {
    running: string;
    // Only where a latest version can be stated truthfully.
    latest: string | null;
    // Null when the row has no "Last checked"; at is null for Never.
    lastChecked: { at: string | null } | null;
  };
  // The quiet line of a failed check, with its {{reason}} and, when one check succeeded, the time
  // of the last one that did.
  failed: (Line & { reason: Line; lastOkAt: string | null }) | null;
  notOffered: Line | null;
  // skip and undo name the version they act on.
  actions: { checkNow: boolean; skip: string | null; undo: string | null; upgrade: boolean };
  // Whether the switch and the release notes belong under this row.
  switch: boolean;
  notes: boolean;
}

// The reasons a check can fail that have words of their own. Anything else gets the general one.
const REASONS = [
  "registry_unreachable",
  "registry_refused",
  "rate_limited",
  "unexpected_answer",
  "trust_root_unavailable",
  "timed_out",
];

const line = (name: string, values?: Record<string, string>): Line =>
  values ? { key: `${KEY}.${name}`, values } : { key: `${KEY}.${name}` };

// bare is a row that shows the running version and nothing a check found (rows 3 and 4).
function bare(state: ReleaseState, row: ReleaseRow, sentence: Line, detail: Line): ReleaseStatus {
  return {
    row,
    sentence,
    detail,
    facts: { running: state.running, latest: null, lastChecked: null },
    failed: null,
    notOffered: null,
    actions: { checkNow: false, skip: null, undo: null, upgrade: false },
    switch: row !== "unavailable",
    notes: false,
  };
}

function failedLine(state: ReleaseState): ReleaseStatus["failed"] {
  const code = state.lastErrorCode;
  if (code === "") return null;
  const lastOkAt = state.lastOkAt ?? null;
  return {
    ...line(lastOkAt === null ? "failedNoSuccess" : "failed"),
    reason: line(`reasons.${REASONS.includes(code) ? code : "other"}`),
    lastOkAt,
  };
}

function notOfferedLine(state: ReleaseState): Line | null {
  if (!state.blocked) return null;
  const why = state.blocked.reason === "incomplete" ? "incomplete" : "unverified";
  return line(`notOffered.${why}`, { version: state.blocked.version });
}

// releaseStatus picks the one row for what the server says; the first that matches wins. canWrite is
// settings.write: without it the sentences are the same and Check now, Skip and Undo are not there
// (D-25). A check that failed, or a newer version that is held back, is never called up to date.
export function releaseStatus(state: ReleaseState, canWrite: boolean): ReleaseStatus {
  if (state.unavailableReason !== "") {
    const why = state.unavailableReason === "other_source" ? "otherSource" : "notRelease";
    return bare(state, "unavailable", line("sentence.unavailable"), line(`detail.${why}`));
  }
  if (!state.enabled) {
    const detail = state.locked
      ? line("detail.offVariable", { var: state.lockVar ?? "" })
      : line("detail.offSetting");
    return bare(state, "off", line("sentence.off"), detail);
  }

  const offer = state.offer?.version ?? null;
  const status: ReleaseStatus = {
    row: "upToDate",
    sentence: line("sentence.upToDate"),
    detail: null,
    facts: {
      running: state.running,
      latest: null,
      lastChecked: { at: state.lastCheckAt ?? null },
    },
    failed: null,
    notOffered: null,
    actions: { checkNow: canWrite, skip: null, undo: null, upgrade: false },
    switch: true,
    notes: false,
  };

  if (!state.lastCheckAt) {
    if (state.checking) {
      return { ...status, row: "firstCheck", sentence: line("sentence.checking") };
    }
    const why = canWrite ? "neverChecked" : "neverCheckedReadOnly";
    return {
      ...status,
      row: "neverChecked",
      sentence: line("sentence.neverChecked"),
      detail: line(`detail.${why}`),
    };
  }

  status.failed = failedLine(state);
  const { skip } = state;
  if (skip) {
    return {
      ...status,
      row: "skipped",
      sentence: line("sentence.skipped", { version: skip.version }),
      detail: { ...line("detail.skipped", { user: skip.userName }), at: skip.at },
      facts: { ...status.facts, latest: offer },
      notOffered: notOfferedLine(state),
      actions: { ...status.actions, undo: canWrite ? skip.version : null, upgrade: true },
      notes: offer !== null,
    };
  }
  if (offer !== null) {
    return {
      ...status,
      row: "available",
      sentence: line("sentence.available", { version: offer }),
      facts: { ...status.facts, latest: offer },
      notOffered: notOfferedLine(state),
      actions: { ...status.actions, skip: canWrite ? offer : null, upgrade: true },
      notes: true,
    };
  }
  if (!state.lastOkAt) {
    return { ...status, row: "neverSucceeded", sentence: line("sentence.neverSucceeded") };
  }
  if (state.blocked) {
    return {
      ...status,
      row: "noneOffered",
      sentence: line("sentence.noneOffered"),
      notOffered: notOfferedLine(state),
    };
  }
  if (status.failed) {
    return { ...status, row: "failedBefore", sentence: line("sentence.upToDateBefore") };
  }
  return { ...status, facts: { ...status.facts, latest: state.running } };
}
