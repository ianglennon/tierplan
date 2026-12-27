// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { act, renderHook } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";

import { resources } from "@/i18n";
import { GENERAL_FAILURES, useT } from "@/i18n/use-t";
import { reportAnswer, resetUpdatingForTests } from "@/lib/updating";

const PAUSED = "TierPlan is being updated, so changes are paused.";

// Words that a general failure uses. A sentence that has some of them is either in GENERAL_FAILURES
// or below, so that one added or reworded waits for a decision.
const SOUNDS_GENERAL =
  /(TierPlan|server) log\b|TierPlan logs|container logs if|something went wrong|keeps happening/i;
const GENERAL_ENDS =
  /check the TierPlan logs if it keeps happening\.$|^Something went wrong\. Try again\.$/;

// These name what failed or what to do about it, so they stay as they are while changes are paused.
const NOT_GENERAL = [
  "https.error.internal.headline",
  "https.error.internal.fix",
  "https.error.internal.fixNoTime",
  "ingressPage.reasons.self_input_invalid",
  "reason.unknown.hint",
  "registries.test.fromEnv.reasons.pull_failed",
  "settings.about.install.reason.other",
  "settings.about.readiness.checks.idle.unknownFix",
  "settings.about.readiness.checks.pulled.unknownFix.other",
  "settings.about.readiness.checks.space.unknownFix",
  "settings.about.readiness.checks.verified.otherFix",
  "settings.about.update.download.why.other",
  "settings.about.update.reason.other",
  "settings.about.update.refusal.other",
  // Only before the first account, when no update can run.
  "setup.errors.server",
];

function sentences(node: unknown, path: string[]): [string, string][] {
  if (typeof node === "string") return [[path.join("."), node]];
  return Object.entries(node as object).flatMap(([k, v]) => sentences(v, [...path, k]));
}
// Each file nests its keys under its own name.
const ENGLISH = new Map(Object.values(resources.en).flatMap((file) => sentences(file, [])));

describe("the sentences that the pause stands in for", () => {
  it("has every general failure sentence as a key, or says why not", () => {
    const undecided = [...ENGLISH]
      .filter(([, words]) => SOUNDS_GENERAL.test(words))
      .map(([key]) => key)
      .filter((key) => !GENERAL_FAILURES.has(key) && !NOT_GENERAL.includes(key));
    expect(undecided).toEqual([]);
  });

  it("holds no key that has gone or that no longer words a general failure", () => {
    expect(GENERAL_FAILURES.size).toBeGreaterThan(30);
    const changed = [...GENERAL_FAILURES].filter(
      (key) => !GENERAL_ENDS.test(ENGLISH.get(key) ?? ""),
    );
    expect(changed).toEqual([]);
    expect(NOT_GENERAL.filter((key) => !ENGLISH.has(key))).toEqual([]);
  });

  it("is said for each of them while paused", async () => {
    const { result } = renderHook(() => useT());
    await act(held);
    for (const key of GENERAL_FAILURES) expect(result.current(key), key).toBe(PAUSED);
  });
});

const held = () =>
  reportAnswer(
    { method: "GET", url: `${window.location.origin}/api/me` },
    Response.json({}, { headers: { "X-TierPlan-Updating": "1" } }),
  );

afterEach(() => {
  resetUpdatingForTests();
});

describe("a form's general failure while TierPlan is updated", () => {
  it.each([
    "common.mutationFailed",
    "teams.create.errors.server",
    "users.create.errors.server",
    "services.refusal.generic",
    "tokens.revoke.failed",
    "git.errors.generic",
  ])("is the paused sentence for %s", async (key) => {
    const { result } = renderHook(() => useT());
    expect(result.current(key)).not.toBe(PAUSED);
    await act(held);
    expect(result.current(key)).toBe(PAUSED);
  });

  it("is also said by a handler that was made before the pause was known", async () => {
    const { result } = renderHook(() => useT());
    const before = result.current;
    await act(held);
    expect(before("teams.create.errors.server")).toBe(PAUSED);
  });

  it.each(["teams.create.errors.taken", "teams.create.title", "envsettings.revoke.failed"])(
    "leaves %s as it is",
    async (key) => {
      const { result } = renderHook(() => useT());
      const words = result.current(key);
      await act(held);
      expect(result.current(key)).toBe(words);
    },
  );
});
