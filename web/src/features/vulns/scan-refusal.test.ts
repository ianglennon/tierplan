// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { describe, expect, it } from "vitest";

import { scanRefusalOf } from "@/features/vulns/scan-refusal";
import { scanStepItem, scanSubRow } from "@/test-vulns";

const step = (code: string) =>
  scanStepItem({
    state: "failed",
    code,
    result: { blocking: "true", overrideAllowed: "true", keys: "[]" },
  });

const sub = (image: string, platform: string, outcome: string, reasonCode = "") =>
  scanSubRow({
    id: `scan:${image}|${platform}`,
    state: "failed",
    result: { phase: "done", image, platform, outcome, ...(reasonCode ? { reasonCode } : {}) },
  });

describe("scanRefusalOf images", () => {
  it("counts an image once however many platforms are refused", () => {
    const refusal = scanRefusalOf([
      step("vuln_blocked"),
      sub("nginx:1.27", "linux/amd64", "blocked"),
      sub("nginx:1.27", "linux/arm64", "blocked"),
      sub("redis:7", "linux/amd64", "blocked"),
    ]);
    expect(refusal?.images.map((i) => i.image)).toEqual(["nginx:1.27", "redis:7"]);
  });

  it("names only the blocked images of a blocked refusal, not the ones that could not be checked", () => {
    const refusal = scanRefusalOf([
      step("vuln_blocked"),
      sub("nginx:1.27", "linux/amd64", "blocked"),
      sub("redis:7", "linux/amd64", "unverified", "db_missing"),
    ]);
    expect(refusal?.images.map((i) => i.image)).toEqual(["nginx:1.27"]);
  });

  it("names only the images that could not be checked in an unverified refusal", () => {
    const refusal = scanRefusalOf([
      step("vuln_unverified"),
      sub("nginx:1.27", "linux/amd64", "unverified", "gate_timeout"),
      sub("nginx:1.27", "linux/arm64", "unverified", "gate_timeout"),
      sub("redis:7", "linux/amd64", "passed"),
    ]);
    expect(refusal?.images).toEqual([
      { image: "nginx:1.27", platform: "linux/amd64", reasonCode: "gate_timeout" },
    ]);
  });
});
