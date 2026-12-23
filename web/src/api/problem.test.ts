// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { describe, expect, it } from "vitest";

import { isNoAnswer, isProblemBody } from "@/api/problem";

describe("isNoAnswer", () => {
  it.each([
    [0, false, true],
    [502, false, true],
    [503, false, true],
    [504, false, true],
    [504, true, true],
    // TierPlan's own words: it answered.
    [502, true, false],
    [503, true, false],
    [500, false, false],
    [500, true, false],
    [403, false, false],
    [409, true, false],
  ])("status %i with a problem body %s: %s", (status, answered, lost) => {
    expect(isNoAnswer(status, answered)).toBe(lost);
  });
});

describe("isProblemBody", () => {
  it.each([
    [{ status: 503 }, true],
    [{ title: "Bad Gateway" }, true],
    [{ type: "agent_policy_denied" }, true],
    [{ message: "no healthy upstream" }, false],
    ["<html>502</html>", false],
    [undefined, false],
    [null, false],
    [[], false],
  ])("%j: %s", (body, is) => {
    expect(isProblemBody(body)).toBe(is);
  });
});
