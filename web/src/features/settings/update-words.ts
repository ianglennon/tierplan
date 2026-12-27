// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

export type OutcomeKind = "updated" | "rolledBack" | "unchanged" | "failed";

export function reasonKey(_code: string): string {
  return "";
}

export function refusalKey(_type: string | undefined, _status?: number): string {
  return "";
}

export function outcomeKind(_last: { outcome: string; nothingChanged: boolean }): OutcomeKind {
  return "updated";
}

export function outcomeKey(_last: { outcome: string; nothingChanged: boolean }): string {
  return "";
}

export function dataKey(_last: {
  outcome: string;
  nothingChanged: boolean;
  dataRestored: boolean;
}): string | null {
  return "";
}
