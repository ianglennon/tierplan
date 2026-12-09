// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { describe, expect, it } from "vitest";

import {
  bandOfThreshold,
  formatThreshold,
  fromTenths,
  THRESHOLD_BAND_FLOORS,
  toTenths,
} from "@/features/vulns/thresholds";

describe("threshold tenths", () => {
  it("round-trips every value from 0.1 to 10.0 exactly (FIND-02)", () => {
    for (let t = 1; t <= 100; t++) {
      expect(toTenths(fromTenths(t))).toBe(t);
      expect(formatThreshold(fromTenths(t))).toMatch(/^\d+\.\d$/);
    }
  });

  it("refuses a value outside 0.1 to 10.0 or with more than one decimal (T-34-03)", () => {
    expect(toTenths(0)).toBeNull();
    expect(toTenths(10.1)).toBeNull();
    expect(toTenths(7.05)).toBeNull();
    expect(toTenths(-1)).toBeNull();
    expect(toTenths(Number.NaN)).toBeNull();
    expect(toTenths(Number.POSITIVE_INFINITY)).toBeNull();
  });

  it("accepts a value within the server's tolerance of a tenth", () => {
    expect(toTenths(7.000000001)).toBe(70);
    expect(toTenths(0.1)).toBe(1);
    expect(toTenths(10)).toBe(100);
  });

  it("formats with one decimal", () => {
    expect(formatThreshold(7)).toBe("7.0");
    expect(formatThreshold(0.1)).toBe("0.1");
    expect(formatThreshold(10)).toBe("10.0");
  });

  it("names a band only on a band floor", () => {
    expect(bandOfThreshold(9)).toBe("critical");
    expect(bandOfThreshold(7)).toBe("high");
    expect(bandOfThreshold(4)).toBe("medium");
    expect(bandOfThreshold(0.1)).toBe("low");
    expect(bandOfThreshold(5.5)).toBe("custom");
    expect(bandOfThreshold(Number.NaN)).toBe("custom");
  });

  it("keeps the band floors of the contract", () => {
    expect(THRESHOLD_BAND_FLOORS).toEqual({ critical: 9, high: 7, medium: 4, low: 0.1 });
  });
});
