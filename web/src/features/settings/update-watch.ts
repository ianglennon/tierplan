// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import type { SelfUpdateInfo, WatchedUpdate } from "@/api/selfupdate";

export type LastUpdate = NonNullable<SelfUpdateInfo["last"]>;

export type StateRead =
  | { kind: "read"; inProgress: SelfUpdateInfo["inProgress"]; last: LastUpdate | null }
  | { kind: "signedOut" }
  | { kind: "forbidden" }
  | { kind: "unread" };

export type Observation =
  | { kind: "silent" }
  | { kind: "answer"; version: string; display: string; held: boolean; state: StateRead };

export interface Watch {
  updateId: string | null;
  version: string;
  stage: "starting" | "restarting" | "proving" | "back" | "checking";
  running: string;
  answering: boolean;
  slow: boolean;
  late: boolean;
  end: { kind: string } | null;
}

export function startWatch(watched: WatchedUpdate, _loaded: string | undefined, _now: number): Watch {
  return {
    updateId: null,
    version: watched.version,
    stage: "starting",
    running: "",
    answering: false,
    slow: false,
    late: false,
    end: null,
  };
}

export function nextWatch(was: Watch, _seen: Observation, _now: number): Watch {
  return was;
}

export async function probe(): Promise<Observation> {
  return { kind: "silent" };
}
