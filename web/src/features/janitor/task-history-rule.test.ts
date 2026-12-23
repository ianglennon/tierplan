// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { describe, expect, it } from "vitest";

import { explainTaskHistory, type SavedRulePolicy } from "@/features/janitor/task-history-rule";
import i18n from "@/i18n";

const KEY = "janitorNodes.taskHistory.rule.";
const k = (name: string) => KEY + name;

const saved = (over: Partial<SavedRulePolicy> = {}): SavedRulePolicy => ({
  enabled: true,
  keepN: 2,
  graceHours: 24,
  nodesWithOwnSettings: 0,
  ...over,
});

const explain = (limit: number, over: Partial<SavedRulePolicy> = {}) =>
  explainTaskHistory({ limit, policy: saved(over) });

const larger = (keep: number) => ({ key: k("larger"), values: { keep, raised: keep + 1 } });

describe("explainTaskHistory, janitor on", () => {
  it("gives the numbers when Docker keeps more than the keep count (5, 2)", () => {
    const rule = explain(5);
    expect(rule.lead).toEqual({ key: k("numbers.lead"), values: { count: 2 } });
    expect(rule.explanation).toEqual({
      key: k("numbers.explanation"),
      values: { limit: 5, old: 4, keep: 2 },
    });
    expect(rule.larger).toBeUndefined();
  });

  it("counts the current task, so (2, 2) leaves 1 and says the keep count is larger", () => {
    const rule = explain(2);
    expect(rule.lead).toEqual({ key: k("numbers.lead"), values: { count: 1 } });
    expect(rule.explanation.values).toEqual({ limit: 2, old: 1, keep: 2 });
    expect(rule.larger).toEqual(larger(2));
  });

  it("does not call a keep count larger when it is exactly what Docker keeps (3, 2)", () => {
    const rule = explain(3);
    expect(rule.lead.values).toEqual({ count: 2 });
    expect(rule.larger).toBeUndefined();
  });

  it.each([0, 1])("leaves no old container with a limit of %i", (limit) => {
    const rule = explain(limit);
    expect(rule.lead).toEqual({ key: k("limitNone.lead") });
    expect(rule.explanation).toEqual({ key: k("limitNone.explanation"), values: { limit } });
    expect(rule.larger).toEqual(larger(2));
  });

  it("leaves none with a keep count of 0 (5, 0)", () => {
    const rule = explain(5, { keepN: 0 });
    expect(rule.lead).toEqual({ key: k("noneKept.lead") });
    expect(rule.explanation).toEqual({ key: k("noneKept.explanation") });
    expect(rule.larger).toBeUndefined();
  });

  it("says nothing about a larger keep count when both leave none (1, 0)", () => {
    const rule = explain(1, { keepN: 0 });
    expect(rule.lead.key).toBe(k("limitNone.lead"));
    expect(rule.larger).toBeUndefined();
  });

  it("applies only the keep count when Docker keeps every task (-1, 2)", () => {
    const rule = explain(-1);
    expect(rule.lead).toEqual({ key: k("keepsAll.lead"), values: { count: 2 } });
    expect(rule.explanation).toEqual({ key: k("keepsAll.explanation") });
    expect(rule.larger).toBeUndefined();
  });

  it("leaves none when Docker keeps every task and the keep count is 0 (-1, 0)", () => {
    const rule = explain(-1, { keepN: 0 });
    expect(rule.lead).toEqual({ key: k("noneKept.lead") });
    expect(rule.explanation).toEqual({ key: k("keepsAll.explanationNone") });
    expect(rule.larger).toBeUndefined();
  });
});

describe("explainTaskHistory, janitor off", () => {
  it("leaves Docker's number alone and names what Clean now keeps (5, 2)", () => {
    const rule = explain(5, { enabled: false });
    expect(rule.lead).toEqual({ key: k("off.lead") });
    expect(rule.explanation).toEqual({ key: k("off.explanation"), values: { count: 4, keep: 2 } });
  });

  it.each([0, 1])("says no old container stays with a limit of %i", (limit) => {
    const rule = explain(limit, { enabled: false });
    expect(rule.lead).toEqual({ key: k("off.lead") });
    expect(rule.explanation).toEqual({ key: k("off.limitNone"), values: { limit } });
  });

  it("says nothing removes them when Docker keeps every task (-1, 2)", () => {
    const rule = explain(-1, { enabled: false });
    expect(rule.lead).toEqual({ key: k("off.lead") });
    expect(rule.explanation).toEqual({ key: k("off.keepsAll"), values: { keep: 2 } });
  });

  it.each([-1, 0, 1, 2, 5])("never says the keep count is larger (limit %i)", (limit) => {
    expect(explain(limit, { enabled: false, keepN: 20 }).larger).toBeUndefined();
  });
});

describe("explainTaskHistory, without numbers", () => {
  it.each([
    ["no limit", { policy: saved() }],
    ["no policy", { limit: 5 }],
    ["neither", {}],
  ])("explains the rule when there is %s", (_, input) => {
    const rule = explainTaskHistory(input);
    expect(rule.lead).toEqual({ key: k("noNumbers.lead") });
    expect(rule.explanation).toEqual({ key: k("noNumbers.explanation") });
    expect(rule.larger).toBeUndefined();
    expect(rule.exceptions).toEqual([
      { key: k("exceptions.graceNoNumbers") },
      { key: k("exceptions.restarts") },
      { key: k("exceptions.nodes") },
      { key: k("exceptions.keep") },
      { key: k("exceptions.removedService") },
    ]);
  });

  it("has no digit in any sentence but max_attempts + 1 and -1", () => {
    const rule = explainTaskHistory({});
    for (const sentence of [rule.lead, rule.explanation, ...rule.exceptions]) {
      const text = String(i18n.t(sentence.key, { ns: "janitorNodes" }));
      expect(text).not.toBe(sentence.key);
      expect(text.replace("+ 1 records", "").replace("-1", "")).not.toMatch(/\d/);
    }
  });
});

describe("explainTaskHistory, exceptions", () => {
  it("lists all five in order where the janitor keeps fewer than Docker", () => {
    expect(explain(5).exceptions).toEqual([
      { key: k("exceptions.grace"), values: { hours: 24 } },
      { key: k("exceptions.restarts") },
      { key: k("exceptions.nodes") },
      { key: k("exceptions.keep") },
      { key: k("exceptions.removedService") },
    ]);
  });

  it.each([1, 24])("carries the grace period of %i hours", (graceHours) => {
    expect(explain(5, { graceHours }).exceptions[0]).toEqual({
      key: k("exceptions.grace"),
      values: { hours: graceHours },
    });
  });

  // "Within the grace period ..., more can be present" is true only when it is the janitor that
  // brings the number down. Where Docker's limit does, nothing more can be present (D-25).
  it.each([
    ["a limit of 0", 0, {}],
    ["a limit of 1", 1, {}],
    ["a keep count equal to what Docker keeps", 3, {}],
    ["a keep count above what Docker keeps", 2, {}],
    ["the janitor off", 5, { enabled: false }],
    ["the janitor off and every task kept", -1, { enabled: false }],
  ])("leaves the grace exception out with %s", (_, limit, over) => {
    expect(explain(limit, over).exceptions).toEqual([
      { key: k("exceptions.restarts") },
      { key: k("exceptions.nodes") },
      { key: k("exceptions.keep") },
      { key: k("exceptions.removedService") },
    ]);
  });

  it.each([
    ["the janitor keeps fewer than Docker", 4, {}],
    ["the keep count is 0", 2, { keepN: 0 }],
    ["Docker keeps every task", -1, {}],
    ["Docker keeps every task and the keep count is 0", -1, { keepN: 0 }],
  ])("keeps the grace exception when %s", (_, limit, over) => {
    expect(explain(limit, over).exceptions[0]?.key).toBe(k("exceptions.grace"));
  });

  it.each([1, 3])("counts %i node(s) with their own settings", (count) => {
    expect(explain(5, { nodesWithOwnSettings: count }).exceptions[2]).toEqual({
      key: k("exceptions.nodesSet"),
      values: { count },
    });
  });
});
