// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery } from "@tanstack/react-query";
import { useEffect, useState } from "react";

import { type Rollout, RolloutRefused, rolloutQuery } from "@/api/rollout";
import { SILENT_AFTER_MS } from "@/components/updating-banner";
import { PROBE_EVERY_MS, probe } from "@/features/settings/update-watch";
import { reportVersion } from "@/lib/updating";

// The read of an update's progress that outlives a restart of the server (FLEET-02, FLEET-03; D-32; the UI spec's
// "Restarting and reconnecting"). While TierPlan is replaced, or its own proxy is, the page is answered by nothing for
// a while. None of that is an error: the page keeps what it last saw and goes on asking. What counts as no answer is
// what the screen that waits for the server's update counts as none, so the same probe asks.

// How often a stopped update is asked about.
export const STOPPED_EVERY_MS = 10_000;

// The states of a run that changes no more.
const CLOSED = new Set(["done", "ended", "failed", "superseded"]);
export const isClosed = (state: string) => CLOSED.has(state);

// How often the page, and the jobs indicator, ask of a run in this state, or false for not at all. A state that they do
// not know is asked about as a stopped one.
export function everyOf(state: string | undefined): number | false {
  if (state === undefined || CLOSED.has(state)) return false;
  return state === "server" || state === "running" ? PROBE_EVERY_MS : STOPPED_EVERY_MS;
}

// Why there may be no answer, from what was last seen: the server is being replaced, or the proxy that the page is
// served through, or neither is known.
export type Lost = "restarting" | "ownProxy" | "other";

function lostFrom({ run, rows }: Rollout): Lost {
  if (run?.state === "server") return "restarting";
  const ownProxy = rows.some(
    (row) =>
      row.kind === "proxy" &&
      row.servesTierplan &&
      (row.state === "updating" || row.state === "verifying"),
  );
  return ownProxy ? "ownProxy" : "other";
}

export function useRolloutWatch() {
  const state = useQuery(rolloutQuery);
  const { data, dataUpdatedAt, refetch } = state;
  // The latest question of the probe went without an answer of TierPlan.
  const [silent, setSilent] = useState(false);
  // A read that failed after a good one says no more than no answer does. A refusal is one of TierPlan's, so not that.
  const failed = state.isError && !(state.error instanceof RolloutRefused);
  const lost = data && (silent || failed) ? lostFrom(data) : null;

  // Also a read that something else made, such as one on window focus, is an answer.
  // biome-ignore lint/correctness/useExhaustiveDependencies: each good read is the reason to run.
  useEffect(() => setSilent(false), [dataUpdatedAt]);

  const every = lost ? PROBE_EVERY_MS : everyOf(data?.run?.state);
  useEffect(() => {
    if (every === false) return;
    let stopped = false;
    let next: ReturnType<typeof setTimeout>;
    async function ask(wait: number) {
      // It tells the pause store by itself whether changes are held.
      const seen = await probe();
      if (stopped) return;
      if (seen.kind === "silent") {
        setSilent(true);
      } else {
        reportVersion({ version: seen.version, display: seen.display });
        // The line goes with the new content, not before it. What the read changes may end this watch for another, so
        // that is said also then.
        await refetch({ cancelRefetch: false });
        setSilent(false);
      }
      if (!stopped) next = setTimeout(ask, wait, wait);
    }
    next = setTimeout(ask, every, every);
    return () => {
      stopped = true;
      clearTimeout(next);
    };
  }, [every, refetch]);

  // The longer line, after as long a silence as the banner's.
  const [long, setLong] = useState(false);
  const isLost = lost !== null;
  useEffect(() => {
    setLong(false);
    if (!isLost) return;
    const wait = setTimeout(() => setLong(true), SILENT_AFTER_MS);
    return () => clearTimeout(wait);
  }, [isLost]);

  return { state, lost, long: isLost && long };
}
