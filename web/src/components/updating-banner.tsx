// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

export const ASK_EVERY_MS = 5000;
export const SILENT_AFTER_MS = 5 * 60_000;

export function hideUpdatingBanner(): () => void {
  return () => {};
}

export function UpdatingBanner() {
  return null;
}
