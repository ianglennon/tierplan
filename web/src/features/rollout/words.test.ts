// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { describe, expect, it, vi } from "vitest";

import {
  failedKey,
  manualKey,
  nameKey,
  noteKey,
  rollbackKey,
  rowLook,
  runKey,
  skippedKey,
} from "@/features/rollout/words";
import i18n from "@/i18n";

// The words of the codes of an update (FLEET-02; D-47; the UI spec's "Rows", "Row notes" and "Why a part failed"). The
// sentences are the UI spec's, written out in full.

// The codes are read from internal/rollout/contract.go, the one place of the contract between versions, so that a new
// one without words fails here. jsdom replaces the URL class, so the path comes from the directory of this file.
const here = (import.meta as unknown as { dirname: string }).dirname;
const { readFileSync } = await vi.importActual<{
  readFileSync(path: string, encoding: "utf8"): string;
}>("node:fs");
const contract = readFileSync(`${here}/../../../../internal/rollout/contract.go`, "utf8");
const codes = (type: string, from = contract) =>
  Array.from(
    from.matchAll(new RegExp(`^\\s*\\w+\\s+${type}\\s*=\\s*"([^"]*)"`, "gm")),
    (match) => match[1] as string,
  );
// The reasons of one of the three groups, told apart by the comment above each.
const reasons = (start: string, end: string) =>
  codes("Reason", contract.split(start)[1]?.split(end)[0] ?? "");

const RUN_STATES = codes("RunState");
const ROW_STATES = codes("RowState");
const KINDS = codes("Kind");
const NOTES = codes("Note");
const ROLLBACKS = codes("Rollback");
const SKIPPED = reasons("// Why a row is skipped.", "// Why a row needs a command by hand.");
const MANUAL = reasons("// Why a row needs a command by hand.", "// Why a row failed.");
const FAILED = reasons("// Why a row failed.", "// Rollback is what came");

const say = (key: string | null, values: Record<string, string> = {}) =>
  key === null ? null : i18n.t(key, { ...values, ns: "updateprogress" });

// Every word of a table has its own row, and no result is a key.
function expectWords(table: Record<string, string>, words: (code: string) => string | null) {
  for (const [code, sentence] of Object.entries(table)) {
    expect([code, say(words(code), { to: "v0.5.1", from: "v0.5.0", node: "n" })]).toEqual([
      code,
      sentence,
    ]);
  }
}

describe("the codes of the contract", () => {
  it("are read from the Go source", () => {
    expect(RUN_STATES).toHaveLength(7);
    expect(ROW_STATES).toHaveLength(7);
    expect(KINDS).toEqual(["proxy", "keepalived", "agent"]);
    expect(NOTES).toHaveLength(3);
    expect(ROLLBACKS).toHaveLength(4);
    expect(SKIPPED).toHaveLength(6);
    expect(MANUAL).toHaveLength(4);
    expect(FAILED).toHaveLength(11);
  });
});

const RUN: Record<string, string> = {
  server: "Updating TierPlan to v0.5.1.",
  running: "Updating your proxies and agents to v0.5.1.",
  halted: "The update to v0.5.1 stopped and is waiting for you.",
  done: "Everything was updated to v0.5.1.",
  ended: "The update to v0.5.1 was ended before it finished.",
  failed: "The update to v0.5.1 didn't work.",
  superseded: "The update to v0.5.1 was closed because TierPlan moved to another version.",
};
const STATES: Record<string, string> = {
  queued: "Queued",
  updating: "Updating",
  verifying: "Verifying",
  done: "Done",
  failed: "Failed",
  skipped: "Skipped",
  manual: "Manual",
};
const NAMES: Record<string, string> = {
  proxy: "n, proxy",
  keepalived: "n, virtual IP",
  agent: "n",
};
const NOTE_WORDS: Record<string, string> = {
  waiting_standby: "Waiting for another node to be ready to take the address.",
  waiting_reconnect: "Waiting for it to connect again.",
  rolling_back: "Rolling back to v0.5.0.",
};
const SKIPPED_WORDS: Record<string, string> = {
  offline: "It was offline. It updates by itself after it's back and this update has finished.",
  unreachable: "TierPlan couldn't reach it.",
  auto_off: "Automatic agent updates are off for this environment.",
  after_failure: "Skipped after it failed. It stays on v0.5.0 until the next update.",
  busy: "Something else was changing this environment for too long.",
  removed: "It isn't there any more.",
};
// Update agent is there only while the environment's automatic updates are off (node-table.tsx), and an agent that the
// update took had them on.
const AGENT_STAYS =
  "Skipped after it failed. It stays on v0.5.0 until the next update. To update it sooner, turn off automatic agent updates in the environment's settings, then choose Update agent there.";
const MANUAL_WORDS: Record<string, string> = {
  version_window: "Its agent is too many versions away for TierPlan to update it.",
  too_old: "Its agent is too old to update itself.",
  self_update_off: "Self-update is turned off on this host.",
  not_allowed: "TierPlan isn't allowed to change it on this host.",
};
const FAILED_WORDS: Record<string, string> = {
  not_started: "The new version didn't start.",
  not_connected: "It didn't connect to TierPlan again.",
  wrong_version: "It came back on another version than expected.",
  not_ready: "The proxy didn't become ready.",
  not_finished: "Swarm didn't finish updating it.",
  no_standby: "No other node was ready to take the virtual IP.",
  holder_unsettled: "The virtual IP didn't settle on one node afterwards.",
  scanner_differs: "The agent reports another scanner version than this release uses.",
  image_unavailable: "The new image couldn't be downloaded.",
  write_failed: "Docker refused the change.",
  timeout: "It didn't finish in time.",
};
const ROLLBACK_WORDS: Record<string, string> = {
  done: "It was rolled back and runs v0.5.0 again.",
  unchanged: "Nothing was changed.",
  not_done: "It wasn't rolled back.",
  unknown: "TierPlan can't tell whether it was rolled back. Check it on the host.",
};

describe("words", () => {
  it("has a row of words for every code of the contract", () => {
    expect(Object.keys(RUN).sort()).toEqual([...RUN_STATES].sort());
    expect(Object.keys(STATES).sort()).toEqual([...ROW_STATES].sort());
    expect(Object.keys(NAMES).sort()).toEqual([...KINDS].sort());
    expect(Object.keys(NOTE_WORDS).sort()).toEqual([...NOTES].sort());
    expect(Object.keys(SKIPPED_WORDS).sort()).toEqual([...SKIPPED].sort());
    expect(Object.keys(MANUAL_WORDS).sort()).toEqual([...MANUAL].sort());
    expect(Object.keys(FAILED_WORDS).sort()).toEqual([...FAILED].sort());
    expect(Object.keys(ROLLBACK_WORDS).sort()).toEqual([...ROLLBACKS].sort());
  });

  it("says each as the UI spec does", () => {
    expectWords(RUN, runKey);
    expectWords(STATES, (code) => rowLook(code).key);
    expectWords(NAMES, nameKey);
    expectWords(NOTE_WORDS, noteKey);
    expectWords(SKIPPED_WORDS, (code) => skippedKey(code, false, "proxy"));
    expectWords({ ...SKIPPED_WORDS, after_failure: AGENT_STAYS }, (code) =>
      skippedKey(code, false, "agent"),
    );
    expectWords(MANUAL_WORDS, manualKey);
    expectWords(FAILED_WORDS, failedKey);
    expectWords(ROLLBACK_WORDS, rollbackKey);
  });

  it("says less of a part skipped after a failure once the hold is gone", () => {
    for (const kind of KINDS) {
      expect(say(skippedKey("after_failure", true, kind))).toBe("Skipped after it failed.");
      expect(say(skippedKey("offline", true, kind))).toBe(SKIPPED_WORDS.offline);
    }
  });

  it("falls to the any other row for a code it does not know, also one that names an object's own", () => {
    for (const code of ["", "new_word", "constructor", "toString"]) {
      expect(say(runKey(code))).toBe("TierPlan can't describe where this update stands.");
      expect(say(rowLook(code).key)).toBe("Unknown");
      expect(say(nameKey(code), { node: "n" })).toBe("n, other part");
      expect(noteKey(code)).toBeNull();
      expect(say(skippedKey(code, false))).toBe("It was skipped.");
      expect(say(manualKey(code))).toBe("TierPlan can't update it. Update it by hand.");
      expect(say(failedKey(code))).toBe(
        "TierPlan has no description for what went wrong. The server log has more.",
      );
      expect(say(rollbackKey(code))).toBe(ROLLBACK_WORDS.unknown);
    }
  });

  it("has a word of its own for a row that a closed update left", () => {
    expect(say(rowLook("notUpdated").key)).toBe("Not updated");
    expect(rowLook("notUpdated").icon.displayName).toBe("CircleMinus");
    expect(rowLook("notUpdated").version).toBe("from");
  });

  it("names the icon and the version rule of a state", () => {
    const looks = Object.fromEntries(
      [...ROW_STATES, "new_word"].map((state) => {
        const { icon, version } = rowLook(state);
        return [state, [icon.displayName, version]];
      }),
    );
    expect(looks).toEqual({
      queued: ["Clock", "from"],
      updating: [undefined, "change"],
      verifying: ["SearchCheck", "change"],
      done: ["CircleCheck", "to"],
      failed: ["CircleX", "kept"],
      skipped: ["CircleMinus", "from"],
      manual: ["Wrench", "from"],
      new_word: ["TriangleAlert", "none"],
    });
  });
});
