// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { type LucideIcon, TriangleAlert } from "lucide-react";

export type VersionRule = "from" | "change" | "to" | "kept" | "none";

export interface RowLook {
  key: string;
  icon: LucideIcon;
  version: VersionRule;
}

export const runKey = (_state: string): string => "";
export const rowLook = (_state: string): RowLook => ({
  key: "",
  icon: TriangleAlert,
  version: "none",
});
export const nameKey = (_kind: string): string => "";
export const noteKey = (_note: string): string | null => null;
export const skippedKey = (_reason: string, _released: boolean): string => "";
export const manualKey = (_reason: string): string => "";
export const failedKey = (_reason: string): string => "";
export const rollbackKey = (_rollback: string): string => "";
