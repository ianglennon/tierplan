// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import type { ReleaseState } from "@/api/releases";

export type ReleaseRow =
  | "unavailable"
  | "off"
  | "firstCheck"
  | "neverChecked"
  | "skipped"
  | "available"
  | "neverSucceeded"
  | "noneOffered"
  | "failedBefore"
  | "upToDate";

export interface Line {
  key: string;
  values?: Record<string, string>;
}

export interface ReleaseStatus {
  row: ReleaseRow;
  sentence: Line;
  detail: (Line & { at?: string }) | null;
  facts: { running: string; latest: string | null; lastChecked: { at: string | null } | null };
  failed: (Line & { reason: Line; lastOkAt: string | null }) | null;
  notOffered: Line | null;
  actions: { checkNow: boolean; skip: string | null; undo: string | null; upgrade: boolean };
  switch: boolean;
  notes: boolean;
}

export function releaseStatus(state: ReleaseState, _canWrite: boolean): ReleaseStatus {
  return {
    row: "upToDate",
    sentence: { key: "settings.about.updates.sentence.upToDate" },
    detail: null,
    facts: { running: state.running, latest: null, lastChecked: null },
    failed: null,
    notOffered: null,
    actions: { checkNow: false, skip: null, undo: null, upgrade: false },
    switch: true,
    notes: false,
  };
}
