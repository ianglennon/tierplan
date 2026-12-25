// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { describe, expect, it } from "vitest";

import type { ReleaseState } from "@/api/releases";
import { type Line, type ReleaseStatus, releaseStatus } from "@/features/settings/release-status";
import i18n from "@/i18n";

// The state table of Settings > About, "TierPlan updates" (50-UI-SPEC; D-01, D-20, D-22, D-23,
// D-24, D-25, D-29). Every sentence is written out here as the spec has it.

const CHECKED_AT = "2026-12-20T10:00:00Z";
const OK_AT = "2026-12-19T10:00:00Z";
const SKIPPED_AT = "2026-12-18T10:00:00Z";

// What a check that ran and found nothing newer leaves, with the switch on.
const BASE: ReleaseState = {
  enabled: true,
  storedEnabled: true,
  locked: false,
  running: "v0.3.0",
  unavailableReason: "",
  offer: null,
  skip: null,
  blocked: null,
  lastCheckAt: CHECKED_AT,
  lastOkAt: CHECKED_AT,
  lastErrorCode: "",
  checking: false,
};
const NEVER: ReleaseState = { ...BASE, lastCheckAt: undefined, lastOkAt: undefined };
const OFFER = { version: "v0.4.0" };
const SKIP = { version: "v0.4.0", userName: "Ada", at: SKIPPED_AT };
const FAILED: Partial<ReleaseState> = { lastErrorCode: "rate_limited", lastOkAt: OK_AT };
const BLOCKED = { version: "v0.5.0", reason: "incomplete" };

const say = (line: Line | null, more: Record<string, string> = {}) =>
  line === null ? null : i18n.t(line.key, { ns: "settings", ...line.values, ...more });

// What the function returns, with its keys turned into the words a person reads. The places of the
// elements the component puts in are marked: <time> and, for a failed check, the reason.
function seen(s: ReleaseStatus) {
  const { checkNow, skip, undo, upgrade } = s.actions;
  return {
    row: s.row,
    sentence: say(s.sentence),
    detail: say(s.detail, { time: "<time>" }),
    running: s.facts.running,
    latest: s.facts.latest,
    lastChecked: s.facts.lastChecked === null ? null : (s.facts.lastChecked.at ?? "Never"),
    failed: s.failed && say(s.failed, { reason: say(s.failed.reason) ?? "", time: "<time>" }),
    notOffered: say(s.notOffered),
    buttons: [
      checkNow ? "checkNow" : null,
      skip === null ? null : `skip ${skip}`,
      undo === null ? null : `undo ${undo}`,
      upgrade ? "upgrade" : null,
    ].filter((b) => b !== null),
    switch: s.switch,
    notes: s.notes,
  };
}

const writer = (over: Partial<ReleaseState>) => seen(releaseStatus({ ...BASE, ...over }, true));
const reader = (over: Partial<ReleaseState>) => seen(releaseStatus({ ...BASE, ...over }, false));

const NOTHING = {
  detail: null,
  latest: null,
  lastChecked: null,
  failed: null,
  notOffered: null,
  buttons: [] as string[],
  switch: true,
  notes: false,
};

const RATE_LIMITED =
  "The last check failed. ghcr.io asked TierPlan to wait before trying again. Last successful check <time>.";

const ROWS: [string, Partial<ReleaseState>, ReturnType<typeof seen>][] = [
  [
    "3: a development build",
    { ...NEVER, running: "dev", unavailableReason: "not_release" },
    {
      ...NOTHING,
      row: "unavailable",
      sentence: "This build doesn't check for new releases.",
      detail: "It isn't a TierPlan release. Development, snapshot and edge builds don't check.",
      running: "dev",
      switch: false,
    },
  ],
  [
    "3: a fork",
    { ...NEVER, unavailableReason: "other_source" },
    {
      ...NOTHING,
      row: "unavailable",
      sentence: "This build doesn't check for new releases.",
      detail: "Its source isn't the TierPlan repository, so TierPlan releases don't apply to it.",
      running: "v0.3.0",
      switch: false,
    },
  ],
  [
    "4: off, by a person",
    { ...NEVER, enabled: false, storedEnabled: false },
    {
      ...NOTHING,
      row: "off",
      sentence: "Checking for new TierPlan releases is off.",
      detail: "It was turned off in these settings. Nothing is contacted for it.",
      running: "v0.3.0",
    },
  ],
  [
    "4: off, by the variable",
    { ...NEVER, enabled: false, locked: true, lockVar: "TIERPLAN_RELEASE_CHECK" },
    {
      ...NOTHING,
      row: "off",
      sentence: "Checking for new TierPlan releases is off.",
      detail:
        "The TIERPLAN_RELEASE_CHECK environment variable turns it off. Nothing is contacted for it.",
      running: "v0.3.0",
    },
  ],
  [
    "5: never checked, a check is running",
    { ...NEVER, checking: true },
    {
      ...NOTHING,
      row: "firstCheck",
      sentence: "Checking for new releases…",
      running: "v0.3.0",
      lastChecked: "Never",
      buttons: ["checkNow"],
    },
  ],
  [
    "6: never checked",
    NEVER,
    {
      ...NOTHING,
      row: "neverChecked",
      sentence: "TierPlan hasn't checked for new releases yet.",
      detail: "The first check runs soon after TierPlan starts, or choose Check now.",
      running: "v0.3.0",
      lastChecked: "Never",
      buttons: ["checkNow"],
    },
  ],
  [
    "7: the offered version is skipped",
    { offer: OFFER, skip: SKIP },
    {
      ...NOTHING,
      row: "skipped",
      sentence: "TierPlan v0.4.0 is skipped.",
      detail: "Skipped by Ada <time>. The notice returns when a higher version is released.",
      running: "v0.3.0",
      latest: "v0.4.0",
      lastChecked: CHECKED_AT,
      buttons: ["checkNow", "undo v0.4.0", "upgrade"],
      notes: true,
    },
  ],
  [
    "7: a skip with only a lower release left",
    { skip: SKIP },
    {
      ...NOTHING,
      row: "skipped",
      sentence: "TierPlan v0.4.0 is skipped.",
      detail: "Skipped by Ada <time>. The notice returns when a higher version is released.",
      running: "v0.3.0",
      lastChecked: CHECKED_AT,
      buttons: ["checkNow", "undo v0.4.0", "upgrade"],
    },
  ],
  [
    "8: a version is offered",
    { offer: OFFER },
    {
      ...NOTHING,
      row: "available",
      sentence: "TierPlan v0.4.0 is available.",
      running: "v0.3.0",
      latest: "v0.4.0",
      lastChecked: CHECKED_AT,
      buttons: ["checkNow", "skip v0.4.0", "upgrade"],
      notes: true,
    },
  ],
  [
    "9: no offer, checks never succeeded",
    { lastOkAt: undefined, lastErrorCode: "rate_limited" },
    {
      ...NOTHING,
      row: "neverSucceeded",
      sentence: "TierPlan hasn't been able to check for new releases.",
      running: "v0.3.0",
      lastChecked: CHECKED_AT,
      failed: "The last check failed. ghcr.io asked TierPlan to wait before trying again.",
      buttons: ["checkNow"],
    },
  ],
  [
    "10: no offer, a newer version is blocked",
    { blocked: BLOCKED },
    {
      ...NOTHING,
      row: "noneOffered",
      sentence: "No newer release is offered.",
      running: "v0.3.0",
      lastChecked: CHECKED_AT,
      notOffered:
        "TierPlan v0.5.0 is published, but not all of its images are there yet, so it isn't offered.",
      buttons: ["checkNow"],
    },
  ],
  [
    "11: no offer, the last check failed",
    FAILED,
    {
      ...NOTHING,
      row: "failedBefore",
      sentence: "TierPlan was up to date at the last successful check.",
      running: "v0.3.0",
      lastChecked: CHECKED_AT,
      failed: RATE_LIMITED,
      buttons: ["checkNow"],
    },
  ],
  [
    "12: up to date",
    {},
    {
      ...NOTHING,
      row: "upToDate",
      sentence: "TierPlan is up to date.",
      running: "v0.3.0",
      latest: "v0.3.0",
      lastChecked: CHECKED_AT,
      buttons: ["checkNow"],
    },
  ],
];

describe("releaseStatus, one row of the state table each", () => {
  it.each(ROWS)("row %s", (_name, state, expected) => {
    expect(writer(state)).toEqual(expected);
  });

  // D-25: the same sentences, without Check now, Skip this version and Undo.
  it.each(ROWS)("row %s, for a person who may not write", (_name, state, expected) => {
    const detail =
      expected.row === "neverChecked"
        ? "The first check runs soon after TierPlan starts."
        : expected.detail;
    expect(reader(state)).toEqual({
      ...expected,
      detail,
      buttons: expected.buttons.filter((b) => b === "upgrade"),
    });
  });
});

describe("the rules that cross the rows", () => {
  const failedToo: [string, Partial<ReleaseState>, string][] = [
    ["a skipped version", { offer: OFFER, skip: SKIP }, "skipped"],
    ["an offer", { offer: OFFER }, "available"],
    ["a blocked version", { blocked: BLOCKED }, "noneOffered"],
  ];

  it.each(failedToo)("shows the failed line under %s", (_name, state, row) => {
    const s = writer({ ...state, ...FAILED });
    expect([s.row, s.failed]).toEqual([row, RATE_LIMITED]);
  });

  it.each([
    ["off", { enabled: false }],
    ["on a build that never checks", { unavailableReason: "not_release" }],
    ["before the first check ended", { lastCheckAt: undefined }],
  ])("shows no failed line and no not-offered line while %s", (_name, over) => {
    const s = writer({ ...over, ...FAILED, blocked: BLOCKED });
    expect([s.failed, s.notOffered]).toEqual([null, null]);
  });

  it("never says up to date after a failed check or with a newer version blocked", () => {
    for (const over of [FAILED, { blocked: BLOCKED }, { ...FAILED, blocked: BLOCKED }]) {
      const s = writer(over);
      expect(s.sentence).not.toBe("TierPlan is up to date.");
      expect(s.latest).toBeNull();
    }
  });

  it.each([
    ["a skipped version", { offer: OFFER, skip: SKIP }],
    ["an offer", { offer: OFFER }],
    ["no offer", {}],
  ])("says a newer version than %s is blocked", (_name, state) => {
    const s = writer({ ...state, blocked: { version: "v0.5.0", reason: "unverified" } });
    expect(s.notOffered).toBe(
      "TierPlan v0.5.0 is published, but its signature couldn't be verified, so it isn't offered.",
    );
  });

  it.each([
    [
      "registry_unreachable",
      "TierPlan couldn't reach ghcr.io. Check that this server can connect to it, directly or through its proxy.",
    ],
    ["registry_refused", "ghcr.io refused the request."],
    ["rate_limited", "ghcr.io asked TierPlan to wait before trying again."],
    ["unexpected_answer", "ghcr.io sent an answer TierPlan couldn't read."],
    [
      "trust_root_unavailable",
      "TierPlan had no usable Sigstore trust root, so it couldn't verify signatures.",
    ],
    ["timed_out", "The check took too long and was stopped."],
    ["something_new", "TierPlan couldn't finish the check."],
    ["constructor", "TierPlan couldn't finish the check."],
  ])("gives the reason of %s", (code, reason) => {
    const s = releaseStatus({ ...BASE, lastOkAt: OK_AT, lastErrorCode: code }, true);
    expect(say(s.failed?.reason ?? null)).toBe(reason);
    expect(s.failed?.lastOkAt).toBe(OK_AT);
  });

  it("leaves out the last success when there was none", () => {
    const s = releaseStatus({ ...BASE, lastOkAt: undefined, lastErrorCode: "timed_out" }, true);
    expect(s.failed?.lastOkAt).toBeNull();
    expect(say(s.failed, { reason: "<reason>" })).toBe("The last check failed. <reason>");
  });

  it("lets off beat an offer, and a build that never checks beat off", () => {
    const off = writer({ enabled: false, offer: OFFER, skip: SKIP, blocked: BLOCKED });
    expect(off).toMatchObject({ row: "off", latest: null, lastChecked: null, notes: false });
    expect(off.buttons).toEqual([]);
    const dev = writer({ unavailableReason: "not_release", enabled: false, offer: OFFER });
    expect(dev).toMatchObject({ row: "unavailable", switch: false, latest: null });
  });

  it("keeps the sentence while a later check runs", () => {
    for (const [name, state, expected] of ROWS.slice(6)) {
      expect(writer({ ...state, checking: true }), name).toEqual(expected);
    }
  });
});
