// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { describe, expect, it, vi } from "vitest";

import {
  dataKey,
  outcomeKey,
  outcomeKind,
  reasonKey,
  refusalKey,
} from "@/features/settings/update-words";
import i18n from "@/i18n";

// The words of a one-click update (SELF-03, SELF-09; D-04, D-41, D-72, D-74): reasons, start
// refusals and the four outcomes. The sentences are the UI spec's, written out in full.

// The server's codes are read from its own source, so that a new one without words fails here.
// jsdom replaces the URL class, so the path comes from the directory of this file.
const here = (import.meta as unknown as { dirname: string }).dirname;
const { readFileSync } = await vi.importActual<{
  readFileSync(path: string, encoding: "utf8"): string;
}>("node:fs");
const source = (path: string) => readFileSync(`${here}/../../../../${path}`, "utf8");
const codesIn = (path: string, pattern: RegExp) =>
  Array.from(source(path).matchAll(pattern), (match) => match[1] as string);

const REASON_CODES = codesIn(
  "proto/selfupdatewire/selfupdatewire.go",
  /^\s*Reason\w+\s+Reason\s*=\s*"([^"]*)"/gm,
);
const DRIVER_CODES = codesIn(
  "internal/selfupdate/driver/driver.go",
  /^\s*Code\w+\s+Code\s*=\s*"([^"]*)"/gm,
);

const say = (key: string | null, values: Record<string, string> = {}) =>
  key === null ? null : i18n.t(key, { ...values, ns: "settings" });

const OTHER_REASON = "TierPlan has no description for what went wrong. The server log has more.";
const STATE_CHANGED =
  "The update stopped partway: its helper was lost, Docker didn't answer, or something else changed the containers.";
const REASONS: Record<string, string> = {
  snapshot_failed: "TierPlan couldn't save a copy of its database before the update.",
  helper_unclaimed: "The helper container that does the update didn't start.",
  server_stopped: "TierPlan stopped before the update began.",
  stop_failed: "The running TierPlan container couldn't be stopped.",
  create_failed: "Docker couldn't create the new container.",
  connect_failed: "The new container couldn't be connected to all of its networks.",
  config_differs: "The new container's settings didn't match the old one's, so it wasn't started.",
  start_failed: "Docker couldn't start the new container.",
  exited: "The new version stopped while starting.",
  restarted: "The new version restarted while it was being checked.",
  unhealthy: "The new version didn't pass its health check.",
  ready_timeout: "The new version didn't become ready in time.",
  restore_failed: "TierPlan couldn't put the database back the way it was.",
  old_unhealthy:
    "The new version failed, and the old one didn't become healthy again straight away.",
  state_changed: STATE_CHANGED,
};

const RESTORED = "Your data is as it was before the update.";
const NOTHING = "Nothing was changed.";
const UNSURE =
  "TierPlan can't say that everything is as it was. Check your environments and stacks.";

describe("update words: reasons", () => {
  it("has a sentence here for each reason of the server, and for no other", () => {
    expect(REASON_CODES).toHaveLength(15);
    expect([...REASON_CODES].sort()).toEqual(Object.keys(REASONS).sort());
  });

  it.each(REASON_CODES)("words %s", (code) => {
    expect(say(reasonKey(code))).toBe(REASONS[code]);
  });

  it.each(["a_new_reason", "unknown", "", "other", "toString"])(
    "gives the last row for %j, and never the code",
    (code) => {
      expect(i18n.exists(reasonKey(code), { ns: "settings" })).toBe(true);
      expect(say(reasonKey(code))).toBe(OTHER_REASON);
    },
  );

  // The reason and the data are two sentences: what is known of the data does not change the reason.
  it.each([
    [true, true],
    [true, false],
    [false, true],
    [false, false],
  ])("says the same of state_changed with %s and %s", (nothingChanged, dataRestored) => {
    const last = { outcome: "failed", reason: "state_changed", nothingChanged, dataRestored };
    expect(say(reasonKey(last.reason))).toBe(STATE_CHANGED);
  });
});

describe("update words: the four outcomes", () => {
  it.each([
    ["updated", false, "updated", "TierPlan was updated to v0.5.1."],
    [
      "rolled_back",
      false,
      "rolledBack",
      "The update to v0.5.1 didn't work, so TierPlan went back to v0.5.0.",
    ],
    ["failed", true, "unchanged", "The update to v0.5.1 didn't start."],
    ["failed", false, "failed", "The update to v0.5.1 failed."],
    ["a_new_outcome", false, "failed", "The update to v0.5.1 failed."],
    ["a_new_outcome", true, "failed", "The update to v0.5.1 failed."],
  ])("reads %s, nothing changed %s, as %s", (outcome, nothingChanged, kind, sentence) => {
    const last = { outcome, nothingChanged };
    expect(outcomeKind(last)).toBe(kind);
    expect(say(outcomeKey(last), { from: "v0.5.0", to: "v0.5.1" })).toBe(sentence);
  });

  // What is said of the data comes from the server's two statements and from nothing else (D-72).
  it.each([
    ["updated", false, false, null],
    ["updated", true, true, null],
    ["rolled_back", false, true, RESTORED],
    ["rolled_back", false, false, UNSURE],
    ["rolled_back", true, false, UNSURE],
    ["failed", false, true, RESTORED],
    ["failed", true, true, RESTORED],
    ["failed", true, false, NOTHING],
    ["failed", false, false, UNSURE],
    ["a_new_outcome", true, false, UNSURE],
  ])(
    "says of the data after %s, nothing changed %s, data restored %s: %s",
    (outcome, nothingChanged, dataRestored, sentence) => {
      expect(say(dataKey({ outcome, nothingChanged, dataRestored }))).toBe(sentence);
    },
  );

  it.each(REASON_CODES)(
    "can't say that all is as it was after %s with neither statement",
    (code) => {
      const last = { outcome: "failed", reason: code, nothingChanged: false, dataRestored: false };
      expect(outcomeKind(last)).toBe("failed");
      expect(say(dataKey(last))).toBe(UNSURE);
    },
  );
});

const OTHER_REFUSAL =
  "TierPlan couldn't start the update. Nothing was started. The server log has the error.";
const RUNNING = "An update is already running. Nothing more was started.";
const NOT_ALLOWED = "You don't have permission to update TierPlan. Nothing was started.";

const REFUSALS: [string, string][] = [
  ["password_empty", "Enter your password."],
  ["current_password_incorrect", "That password isn't right."],
  ["rate_limited", "Too many password attempts. Wait a minute and try again."],
  [
    "offer_changed",
    "The release on offer changed while this window was open. Nothing was started. Check the new version, then try again.",
  ],
  ["update_in_progress", RUNNING],
  ["updating", RUNNING],
  ["not_ready", "TierPlan isn't ready to update. Nothing was started."],
  [
    "busy",
    "Some work didn't finish in time, so the update didn't start. Nothing was changed. Wait a moment and try again.",
  ],
  [
    "release_not_verified",
    "TierPlan couldn't verify the signature of v0.5.1, so it won't install it. Nothing was started.",
  ],
  [
    "shape_unsupported",
    "TierPlan can't update this kind of install in one click. Nothing was started.",
  ],
  [
    "image_settings_unreadable",
    "TierPlan couldn't read the settings of the image it runs from, so it can't copy your container safely. Nothing was started. Update by hand with the steps in About.",
  ],
  [
    "data_volume_unsupported",
    "The volume that holds TierPlan's data doesn't support something a one-click update needs. Nothing was started. Update by hand with the steps in About.",
  ],
];

describe("update words: start refusals", () => {
  it.each(REFUSALS)("words %s", (type, sentence) => {
    expect(say(refusalKey(type, 409), { version: "v0.5.1" })).toBe(sentence);
  });

  it("has words for every refusal of the server's start", () => {
    expect(DRIVER_CODES).toHaveLength(8);
    for (const code of DRIVER_CODES) {
      expect(REFUSALS.map(([type]) => type)).toContain(code);
    }
  });

  it.each(["", "forbidden", "csrf_failed", undefined])("says of a 403 with type %j", (type) => {
    expect(say(refusalKey(type, 403))).toBe(NOT_ALLOWED);
  });

  it.each([
    "a_new_code",
    "self_update_unavailable",
    "validation_failed",
    "toString",
    "",
    undefined,
  ])("gives the last row for %j, and never the code", (type) => {
    expect(i18n.exists(refusalKey(type), { ns: "settings" })).toBe(true);
    expect(say(refusalKey(type, 500))).toBe(OTHER_REFUSAL);
    expect(say(refusalKey(type))).toBe(OTHER_REFUSAL);
  });
});
