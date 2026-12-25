// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import type { ReadinessInfo } from "@/api/selfupdate";

export interface Line {
  key: string;
  values?: Record<string, string | number>;
  mono?: Record<string, string>;
}

export interface CheckLine {
  id: string;
  state: "failed" | "unknown" | "passed";
  sentence: Line;
  busy: Line[];
  details: Line[];
  command: string | null;
}

export interface ReadinessStatus {
  row: "noTarget" | "notReady" | "notCapable" | "capabilityUnknown" | "ready";
  summary: Line;
  muted: Line | null;
  checks: CheckLine[];
}

export function readinessStatus(_answer: ReadinessInfo): ReadinessStatus {
  return { row: "notReady", summary: { key: "" }, muted: null, checks: [] };
}
