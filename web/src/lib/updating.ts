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
      paused: held,
      answers: held ? state.answers + 1 : state.answers,
      loaded: state.loaded ?? version,
      current: version ?? state.current,
    });
  }
  if (refused && CHANGES.has(method) && !OWN_WORDS.has(path)) {
    for (const listener of refusalListeners) listener();
  }
}

export function resetUpdatingForTests(): void {
  set(START);
}
