// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { describe, expect, it, vi } from "vitest";

import {
  dataKey,
  downloadKey,
  outcomeKey,
  outcomeKind,
  reasonKey,
  refusalKey,
} from "@/features/settings/update-words";
import i18n from "@/i18n";

// The words of a one-click update (SELF-03, SELF-09; D-04, D-41, D-72, D-74): reasons, start
// refusals, the four outcomes and why a download failed. The sentences are the UI spec's, written
// out in full.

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

// The codes a job of a download can end with: its own, those of a pull, the one of another release
// and the one of a restart.
const DOWNLOAD_GO = "internal/selfupdate/driver/download.go";
const DRIVER_GO = "internal/selfupdate/driver/driver.go";
const downloadBlock =
  source(DOWNLOAD_GO).split("// The codes of a failed download")[1]?.split("\n)\n")[0] ?? "";
const driverCode = (name: string) =>
  codesIn(DRIVER_GO, new RegExp(`^\\s*${name}\\s+Code\\s*=\\s*"([^"]*)"`, "gm"));
const JOB_CODES = [
  ...Array.from(downloadBlock.matchAll(/=\s*"([^"]*)"/g), (match) => match[1] as string),
  ...codesIn("internal/dockerx/images.go", /^\s*PullCode\w+\s*=\s*"([^"]*)"/gm),
  ...codesIn("internal/jobs/jobs.go", /^\s*CodeInterrupted\s*=\s*"([^"]*)"/gm),
  ...driverCode("CodeOfferChanged"),
];

// The problem types of a refused request for a download.
const REFUSAL_TYPES = [
  ...new Set(codesIn(DOWNLOAD_GO, /refuse\((Code\w+)\)/g).flatMap(driverCode)),
  ...codesIn(
    "internal/api/settings_selfupdate_download.go",
    /problemTooManyDownloads = "([^"]*)"/g,
  ),
  ...codesIn("internal/api/settings_selfupdate.go", /problemSelfUpdateUnavailable = "([^"]*)"/g),
  ...codesIn("internal/api/pulls.go", /problemJobsUnavail\s*=\s*"([^"]*)"/g),
  ...codesIn("internal/httpx/hold.go", /ProblemUpdating\s*=\s*"([^"]*)"/g),
];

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

// The sentences of a swarm service that replace those of a container (D-07, D-17, D-18).
const SERVICE_REASONS: Record<string, string> = {
  stop_failed: "Swarm couldn't stop the running TierPlan.",
  create_failed: "TierPlan couldn't change its swarm service.",
  start_failed: "Swarm couldn't start a task with the new version.",
  config_differs:
    "The new TierPlan didn't run on this node with the same data directory, so it wasn't kept.",
  state_changed:
    "The update stopped partway: its helper was lost, Docker didn't answer, or something else changed TierPlan's service, such as a stack deploy.",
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
    expect(say(reasonKey(code, false))).toBe(REASONS[code]);
  });

  it.each(REASON_CODES)("words %s of a swarm service", (code) => {
    expect(say(reasonKey(code, true))).toBe(SERVICE_REASONS[code] ?? REASONS[code]);
  });

  it("has a swarm's own sentence for a reason of the server only", () => {
    const own = JSON.parse(source("web/src/i18n/en/settings.json")).settings.about.update
      .reasonService as Record<string, string>;
    expect(own).toEqual(SERVICE_REASONS);
    for (const code of Object.keys(own)) expect(REASON_CODES).toContain(code);
  });

  it.each(REASON_CODES)("words %s as of a container where the server says nothing", (code) => {
    expect(say(reasonKey(code, undefined))).toBe(REASONS[code]);
  });

  it.each(["a_new_reason", "unknown", "", "other", "toString"])(
    "gives the last row for %j, and never the code",
    (code) => {
      for (const service of [false, true]) {
        expect(i18n.exists(reasonKey(code, service), { ns: "settings" })).toBe(true);
        expect(say(reasonKey(code, service))).toBe(OTHER_REASON);
      }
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
    expect(say(reasonKey(last.reason, false))).toBe(STATE_CHANGED);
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
const REST_RUNNING =
  "The last update is still running on your proxies and agents. Nothing was started. You can update again when it has finished.";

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
  ["rollout_running", REST_RUNNING],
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
    "This install can't be updated in one click. Nothing was started. How TierPlan was installed says why.",
  ],
  [
    "image_settings_unreadable",
    "TierPlan couldn't read the settings of the image it runs from, so it can't copy your container safely. Nothing was started. Update by hand with the steps in About.",
  ],
  [
    "install_unreadable",
    "Docker didn't answer, so TierPlan couldn't read how it's installed. Nothing was started. Try again.",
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
    expect(DRIVER_CODES).toHaveLength(10);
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

const IN_THE_LOG = "The server log has the error.";
const REFUSED_DOWNLOAD = "The registry refused the download.";
const WHY: Record<string, string> = {
  not_verified: "Its signature couldn't be verified, so TierPlan won't install it.",
  signature_unavailable:
    "TierPlan couldn't get its signature from the registry. Try again in a moment.",
  offer_changed: "It's no longer the release on offer.",
  image_not_found: "The registry doesn't have the image.",
  rate_limited: "The registry is limiting downloads. Try again later.",
  registry_unreachable: "The host couldn't reach the registry. Check its network.",
  registry_tls: "The host couldn't make a secure connection to the registry.",
  pull_denied: REFUSED_DOWNLOAD,
  pull_unauthorized: REFUSED_DOWNLOAD,
  no_space: "The host doesn't have enough free space for the image.",
  engine_unreachable: "Docker didn't answer.",
  interrupted: "TierPlan restarted during the download.",
  registry_http: IN_THE_LOG,
  registry_http_fallback: IN_THE_LOG,
  invalid_reference: IN_THE_LOG,
  pull_failed: IN_THE_LOG,
  // Told by its own line, "Download cancelled.", and not by an alert.
  cancelled: IN_THE_LOG,
};

const RUNS = "An update is running.";
const WHY_REFUSED: [string, number, string][] = [
  ["shape_unsupported", 409, "This install can't be updated in one click."],
  [
    "install_unreadable",
    409,
    "Docker didn't answer, so TierPlan couldn't read how it's installed. Try again.",
  ],
  ["offer_changed", 409, "It's no longer the release on offer."],
  ["update_in_progress", 409, RUNS],
  ["updating", 503, RUNS],
  ["self_update_unavailable", 409, "This server can't update itself."],
  ["too_many_jobs", 429, "You have too many jobs running. Wait for one to finish, then try again."],
  ["jobs_unavailable", 503, "TierPlan can't start a job right now. Try again in a moment."],
];
const NOT_YOURS = "You don't have permission to download it.";

describe("update words: why a download failed", () => {
  it("has a sentence here for each code a job can end with, and for no other", () => {
    expect([...JOB_CODES].sort()).toEqual(Object.keys(WHY).sort());
  });

  it.each(JOB_CODES)("words %s", (code) => {
    expect(say(downloadKey(code))).toBe(WHY[code]);
  });

  it.each(["a_new_code", "", "other", "toString", "shape_unsupported", "too_many_jobs"])(
    "gives the last row for a job's %j, and never the code",
    (code) => {
      expect(i18n.exists(downloadKey(code), { ns: "settings" })).toBe(true);
      expect(say(downloadKey(code))).toBe(IN_THE_LOG);
    },
  );

  it("has a sentence here for each refusal of the request, and for no other", () => {
    expect([...REFUSAL_TYPES].sort()).toEqual(WHY_REFUSED.map(([type]) => type).sort());
  });

  it.each(WHY_REFUSED)("words a refusal %s", (type, status, sentence) => {
    expect(say(downloadKey(type, status))).toBe(sentence);
  });

  it.each(["", "forbidden", "csrf_failed"])("says of a 403 with type %j", (type) => {
    expect(say(downloadKey(type, 403))).toBe(NOT_YOURS);
  });

  // A job's rate_limited is the registry's. A refused request with that type is not about it.
  it.each(["a_new_code", "rate_limited", "validation_failed", "internal", ""])(
    "gives the last row for a refusal %j",
    (type) => {
      expect(say(downloadKey(type, 500))).toBe(IN_THE_LOG);
    },
  );
});
