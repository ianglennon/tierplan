// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Whether TierPlan is being updated and so refuses every change (D-12, D-44). The state lives here,
// outside React: the client reports each answer, and the banner, the toasts and the forms read it.
//
// An answer says so by its header, which plain reads carry too (D-70), or by the problem type of its
// refusal. A status alone says nothing: a proxy answers 503 by itself. Only TierPlan's own answer to
// GET /api/version without the header ends the pause.

import { useSyncExternalStore } from "react";

import { readProblem } from "@/api/problem";
import { stripBase } from "@/lib/base-path";

export const UPDATING_HEADER = "X-TierPlan-Updating";
const UPDATING_PROBLEM = "updating";

const CHANGES = new Set(["POST", "PUT", "PATCH", "DELETE"]);

// The sign-in form says in its own words that it was held, and nothing there was to be saved.
const OWN_WORDS = new Set(["/api/auth/login"]);

interface Version {
  version: string;
  // The version with its commit, which tells two builds of one version apart.
  display: string;
}

export interface PauseState {
  paused: boolean;
  // How many answers have said so, which tells a reader that TierPlan still answers.
  answers: number;
  // The version of the first answer to GET /api/version, which is the one that served this page, and
  // of the latest one.
  loaded?: Version;
  current?: Version;
  // Whether a change was refused for the pause and nothing asked since then can have failed for a
  // reason of its own. A form that is still open then says why, also once the pause is over.
  refused?: boolean;
}

const START: PauseState = { paused: false, answers: 0 };

let state: PauseState = START;
const watchers = new Set<() => void>();
const refusalListeners = new Set<() => void>();

function set(next: PauseState): void {
  state = next;
  for (const watcher of watchers) watcher();
}

function watch(watcher: () => void): () => void {
  watchers.add(watcher);
  return () => {
    watchers.delete(watcher);
  };
}

export function isPaused(): boolean {
  return state.paused;
}

export function usePaused(): boolean {
  return useSyncExternalStore(watch, isPaused);
}

// pauseReason says whether a general failure is taken to be the pause: "now" while it lasts, "before"
// when it is over and the failure on the screen can only be of a change that it refused.
export function pauseReason(): "now" | "before" | undefined {
  if (state.paused) return "now";
  return state.refused ? "before" : undefined;
}

export function usePauseReason(): "now" | "before" | undefined {
  return useSyncExternalStore(watch, pauseReason);
}

// forgetRefused ends "before": from here on a failure has a reason of its own.
function forgetRefused(): void {
  if (state.refused) set({ ...state, refused: false });
}

// reportChange is told of each change before it is sent. Its failure is not the old refusal, also when
// no answer comes.
export function reportChange(): void {
  if (!state.paused) forgetRefused();
}

export function usePauseState(): PauseState {
  return useSyncExternalStore(watch, () => state);
}

// onChangeRefused tells fn of each change TierPlan refused for an update. It returns the function
// that stops that.
export function onChangeRefused(fn: () => void): () => void {
  refusalListeners.add(fn);
  return () => {
    refusalListeners.delete(fn);
  };
}

async function body(response: Response): Promise<unknown> {
  try {
    return await response.clone().json();
  } catch {
    return undefined;
  }
}

// versionIn reads TierPlan's answer to GET /api/version; a page of a proxy is none.
async function versionIn(response: Response): Promise<Version | undefined> {
  const data = await body(response);
  if (typeof data !== "object" || data === null) return undefined;
  if (!("version" in data) || typeof data.version !== "string") return undefined;
  const display = "display" in data && typeof data.display === "string" ? data.display : undefined;
  return { version: data.version, display: display ?? data.version };
}

// reportAnswer takes in what an answer says of the pause. The client calls it for every answer; a
// request that goes around the client calls it itself. It reads a copy, never the body itself.
export async function reportAnswer(
  request: { method: string; url: string },
  response: Response,
): Promise<void> {
  const method = request.method.toUpperCase();
  const path = stripBase(new URL(request.url, window.location.origin).pathname);
  const refused =
    response.status === 503 &&
    readProblem(await body(response), response).type === UPDATING_PROBLEM;
  const held = refused || response.headers.has(UPDATING_HEADER);
  const version =
    method === "GET" && path === "/api/version" && response.ok
      ? await versionIn(response)
      : undefined;

  if (held || version) {
    set({
      ...state,
      paused: held,
      answers: held ? state.answers + 1 : state.answers,
      loaded: state.loaded ?? version,
      current: version ?? state.current,
    });
  }
  if (refused && CHANGES.has(method) && !OWN_WORDS.has(path)) {
    if (!state.refused) set({ ...state, refused: true });
    for (const listener of refusalListeners) listener();
  } else if (
    !held &&
    (CHANGES.has(method) ? !response.ok : !state.paused && response.status >= 500)
  ) {
    forgetRefused();
  }
}

// reportVersion is for a page that read the version that answers by itself, and waits on what TierPlan runs. Another
// version than the one the page was loaded with says that TierPlan was updated, also where no answer of the pause was
// ever seen: that counts as one, so that the banner offers the reload.
export function reportVersion(version: Version): void {
  const loaded = state.loaded ?? version;
  const unseen = version.display !== loaded.display && !state.paused && state.answers === 0;
  if (state.loaded && state.current?.display === version.display && !unseen) return;
  set({ ...state, loaded, current: version, answers: unseen ? 1 : state.answers });
}

export function resetUpdatingForTests(): void {
  set(START);
}
