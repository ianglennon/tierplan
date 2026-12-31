// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { isProblemBody } from "@/api/problem";
import type { SelfUpdateInfo, WatchedUpdate } from "@/api/selfupdate";
import { apiUrl } from "@/lib/base-path";
import { reportAnswer, UPDATING_HEADER } from "@/lib/updating";

// How a page that waits for an update reads what the server answers (SELF-08, SELF-09; D-43, D-45;
// the UI spec's "The waiting screen"). For a minute or more the page talks to a server that is held,
// then to nothing, then to an unproven one, then perhaps to the old one. None of it is an error, and
// only a result of this very update ends the waiting. probe asks, nextWatch decides, and the screen
// draws what it decided.

// How often the screen asks.
export const PROBE_EVERY_MS = 2000;
// One question gives up after this.
export const PROBE_LIMIT_MS = 3000;
// From here on the screen says that this takes longer than usual.
export const SLOW_AFTER_MS = 2 * 60_000;
// How long until the update is late, when the server did not say.
export const GIVE_UP_AFTER_MS = 35 * 60_000;
// How long TierPlan has to answer with no sign of the update before the page says so.
export const CALM_MS = 30_000;
// The same for a start that got no answer and shows no update yet. The server holds nothing while it
// prepares a start (the install, the image's settings, up to a minute for the signature), so one can
// still begin this long after it was sent.
export const LOST_CALM_MS = 3 * 60_000;

export type LastUpdate = NonNullable<SelfUpdateInfo["last"]>;

// What came of the read of the state.
export type StateRead =
  | {
      kind: "read";
      inProgress: SelfUpdateInfo["inProgress"];
      last: LastUpdate | null;
      // Left out as the server leaves it out: there is no update of proxies and agents on record.
      progress?: SelfUpdateInfo["progress"];
    }
  // TierPlan says that the session is gone, or that this person may not read the state.
  | { kind: "signedOut" }
  | { kind: "forbidden" }
  // No answer to this one request, or one that says nothing of the update.
  | { kind: "unread" };

export type Observation =
  // Nothing of TierPlan answered.
  | { kind: "silent" }
  | { kind: "answer"; version: string; display: string; held: boolean; state: StateRead };

// The sentence of the screen while it waits.
export type Stage = "starting" | "restarting" | "proving" | "back" | "checking";

export type End =
  // follow says that proxies or agents are still to be followed (Phase 54, D-32).
  | { kind: "updated"; follow?: true }
  // Any other result of this update. changed says that another version runs than the page's.
  | { kind: "outcome"; last: LastUpdate; changed: boolean }
  // TierPlan answers, holds nothing and has no result of this update.
  | { kind: "noRecord"; version: string; changed: boolean }
  | { kind: "signedOut"; changed: boolean }
  | { kind: "forbidden" }
  // A start that got no answer, of which TierPlan shows nothing.
  | { kind: "notStarted" };

export interface Watch {
  // Null while it is not known that an update began.
  updateId: string | null;
  // The version the update is to.
  version: string;
  // How TierPlan was installed, when the start gave it. It changes only what is said when late.
  shape: WatchedUpdate["shape"];
  // The last result the page knew of before a start that got no answer.
  previous: string | undefined;
  // The display of the version the page was loaded with, when known.
  loaded: string | undefined;
  // The display of the version that answered this watch first.
  first: string | undefined;
  // The browser's clock at the answer to the start. It is compared with nothing of the server's.
  since: number;
  giveUpAfterMs: number;
  stage: Stage;
  // The version that answered last.
  running: string;
  // The latest question was answered.
  answering: boolean;
  // A question went without an answer at some time.
  quiet: boolean;
  // Since when the answers show no update, or null.
  calmSince: number | null;
  slow: boolean;
  // Longer than the server's limit. It is no end: the screen goes on asking.
  late: boolean;
  // Set once, and then the watch changes no more.
  end: End | null;
}

export function startWatch(watched: WatchedUpdate, loaded: string | undefined, now: number): Watch {
  const unknown = "unknown" in watched;
  const limit = unknown ? 0 : watched.giveUpAfterSeconds * 1000;
  return {
    updateId: unknown ? null : watched.updateId,
    version: watched.version,
    shape: watched.shape,
    previous: unknown ? watched.previous : undefined,
    loaded,
    first: undefined,
    since: now,
    giveUpAfterMs: limit > 0 ? limit : GIVE_UP_AFTER_MS,
    stage: unknown ? "checking" : "starting",
    running: "",
    answering: false,
    quiet: false,
    calmSince: null,
    slow: false,
    late: false,
    end: null,
  };
}

// The watch after one more observation. It is pure: the same watch, observation and time give the
// same watch.
export function nextWatch(was: Watch, seen: Observation, now: number): Watch {
  if (was.end) return was;
  const waited = now - was.since;
  const next: Watch = {
    ...was,
    answering: seen.kind === "answer",
    slow: waited >= SLOW_AFTER_MS,
    late: waited >= was.giveUpAfterMs,
  };
  if (seen.kind === "silent") {
    next.quiet = true;
    next.calmSince = null;
    if (next.updateId !== null) next.stage = "restarting";
    return next;
  }

  // Another version than the page's own, so the page is to be loaded anew. Without the page's own
  // version the one the update is to stands for a change.
  const changed =
    was.loaded === undefined ? seen.version === was.version : seen.display !== was.loaded;
  // Whether the update has changed what runs. The page's version says nothing of that: it can be
  // older than what ran when the update began, after an earlier update.
  next.first = was.first ?? seen.display;
  const moved = seen.version === was.version || seen.display !== next.first;
  const { state } = seen;
  next.running = seen.version;
  if (state.kind === "signedOut") return { ...next, end: { kind: "signedOut", changed } };
  if (state.kind === "forbidden") return { ...next, end: { kind: "forbidden" } };

  if (state.kind === "read") {
    const { inProgress, last, progress } = state;
    if (next.updateId === null) {
      if (inProgress) {
        next.updateId = inProgress.updateId;
        next.version = inProgress.to;
      } else if (last && last.updateId !== was.previous && last.to === was.version) {
        // It began and ended while no answer came.
        next.updateId = last.updateId;
      }
    }
    if (last && last.updateId === next.updateId) {
      if (last.outcome !== "updated") {
        return { ...next, end: { kind: "outcome", last, changed } };
      }
      // Done, and said so once the new version answers too.
      if (seen.version === last.to || moved) {
        const follow = progress?.hasRows ? ({ follow: true } as const) : {};
        return { ...next, end: { kind: "updated", ...follow } };
      }
      next.calmSince = null;
    } else if (seen.held || inProgress) {
      next.calmSince = null;
    } else {
      next.calmSince ??= now;
      if (now - next.calmSince >= (next.updateId === null ? LOST_CALM_MS : CALM_MS)) {
        // That nothing was changed is said only when TierPlan shows exactly what it showed before.
        const untouched = next.updateId === null && !moved && last?.updateId === was.previous;
        return {
          ...next,
          end: untouched
            ? { kind: "notStarted" }
            : { kind: "noRecord", version: seen.version, changed },
        };
      }
    }
  }

  if (next.updateId === null) next.stage = "checking";
  else if (moved && seen.held) next.stage = "proving";
  else next.stage = next.quiet || moved ? "back" : "starting";
  return next;
}

interface Answered {
  status: number;
  body: unknown;
  held: boolean;
}

// One question, past the typed client, so that nothing reacts to a session that is gone. Null is no
// answer: a dropped connection, too long a wait or a body that is not JSON. The abort covers the
// body too.
async function ask(path: string): Promise<Answered | null> {
  const abort = new AbortController();
  const limit = setTimeout(() => abort.abort(), PROBE_LIMIT_MS);
  const url = apiUrl(path);
  try {
    const response = await globalThis.fetch(url, {
      cache: "no-store",
      credentials: "same-origin",
      signal: abort.signal,
    });
    // The banner does not ask while the screen is up, so it learns from here when the pause ends.
    await reportAnswer({ method: "GET", url }, response);
    const body: unknown = await response.json();
    return { status: response.status, body, held: response.headers.has(UPDATING_HEADER) };
  } catch {
    return null;
  } finally {
    clearTimeout(limit);
  }
}

function isRecord(v: unknown): v is Record<string, unknown> {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}

function stateOf(answer: Answered | null): StateRead {
  if (!answer) return { kind: "unread" };
  const { status, body } = answer;
  if (status === 200 && isRecord(body) && typeof body.button === "string") {
    const state = body as SelfUpdateInfo;
    const { inProgress, last, progress } = state;
    return { kind: "read", inProgress, last, progress };
  }
  if (!isProblemBody(body)) return { kind: "unread" };
  if (status === 401) return { kind: "signedOut" };
  if (status === 403) return { kind: "forbidden" };
  return { kind: "unread" };
}

// The version, then the state. Without an answer of TierPlan to the first there is nothing to ask
// the second of.
export async function probe(): Promise<Observation> {
  const version = await ask("/api/version");
  const body = version?.body;
  if (version?.status !== 200 || !isRecord(body) || typeof body.version !== "string") {
    return { kind: "silent" };
  }
  const state = await ask("/api/settings/self-update");
  return {
    kind: "answer",
    version: body.version,
    display: typeof body.display === "string" ? body.display : body.version,
    held: version.held || (state?.held ?? false),
    state: stateOf(state),
  };
}
