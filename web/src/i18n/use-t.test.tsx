// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { act, renderHook } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";

import { useT } from "@/i18n/use-t";
import { reportAnswer, resetUpdatingForTests } from "@/lib/updating";

const PAUSED = "Changes are paused while TierPlan is updated. Nothing was saved.";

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
