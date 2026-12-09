// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// A threshold is a CVSS score from 0.1 to 10.0 with one decimal. The server keeps it in tenths and
// sends and takes it as a number of points. These helpers convert, check and label a threshold the
// person types or the server sends. They never place a finding in a band: the server does that.

// THRESHOLD_BAND_FLOORS are the lowest scores of the four bands a ThresholdField offers.
export const THRESHOLD_BAND_FLOORS = { critical: 9, high: 7, medium: 4, low: 0.1 } as const;

export type ThresholdBand = keyof typeof THRESHOLD_BAND_FLOORS;

const MIN_TENTHS = 1;
const MAX_TENTHS = 100;
// As the server's thresholdTolerance: how far a value may sit from a multiple of 0.1.
const TOLERANCE = 1e-6;

// toTenths converts a threshold to tenths of a point by the server's rule, or answers null for a value
// outside 0.1 to 10.0 or one not within a millionth of a multiple of 0.1.
export function toTenths(value: number): number | null {
  if (!Number.isFinite(value)) {
    return null;
  }
  const tenths = Math.round(value * 10);
  if (Math.abs(value - tenths / 10) > TOLERANCE) {
    return null;
  }
  if (tenths < MIN_TENTHS || tenths > MAX_TENTHS) {
    return null;
  }
  return tenths;
}

// fromTenths converts tenths of a point to the threshold the server sends and takes.
export function fromTenths(tenths: number): number {
  return tenths / 10;
}

// formatThreshold writes a threshold with exactly one decimal, "7.0".
export function formatThreshold(value: number): string {
  return value.toFixed(1);
}

// bandOfThreshold names the band whose floor a threshold sits on, or "custom" for any other value.
export function bandOfThreshold(value: number): ThresholdBand | "custom" {
  const tenths = toTenths(value);
  if (tenths === null) {
    return "custom";
  }
  for (const band of Object.keys(THRESHOLD_BAND_FLOORS) as ThresholdBand[]) {
    if (toTenths(THRESHOLD_BAND_FLOORS[band]) === tenths) {
      return band;
    }
  }
  return "custom";
}
