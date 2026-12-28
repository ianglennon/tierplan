// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { focusManager, onlineManager, QueryClient, QueryObserver } from "@tanstack/react-query";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { SELF_UPDATE_KEY, selfUpdateQuery } from "@/api/selfupdate";

// The state of an update of TierPlan (GET /api/settings/self-update). The server asks its engine at
// every read, so it is read again only while an update or a download is running.

const IDLE = { button: "show", inProgress: null, download: null, last: null };
const RUNNING = {
  updateId: "up-1",
  from: "v0.5.0",
  to: "v0.5.1",
  startedAt: "2026-12-27T08:00:00Z",
  startedBy: "ian",
};
const UPDATING = { ...IDLE, button: "hidden", inProgress: RUNNING };
const download = (state: string) => ({
  ...IDLE,
  download: { jobId: "job-1", version: "v0.5.1", state },
});

let answers: object[];
let reads: number;
let client: QueryClient;
let stop: () => void;

beforeEach(() => {
  vi.useFakeTimers();
  reads = 0;
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      expect(new URL(req.url).pathname).toBe("/api/settings/self-update");
      reads++;
      // The last answer stays.
      return Response.json(answers.length > 1 ? answers.shift() : answers[0]);
    }),
  );
});

afterEach(() => {
  stop();
  client.clear();
  focusManager.setFocused(undefined);
  onlineManager.setOnline(true);
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

async function watch(...given: object[]) {
  answers = given;
  stop = new QueryObserver(client, selfUpdateQuery).subscribe(() => {});
  await vi.advanceTimersByTimeAsync(0);
}

const advance = (ms: number) => vi.advanceTimersByTimeAsync(ms);
const seen = () => client.getQueryData(selfUpdateQuery.queryKey);

describe("the state of an update", () => {
  it("sits below the key of everything about the server's own update", () => {
    stop = () => {};
    expect(selfUpdateQuery.queryKey.slice(0, SELF_UPDATE_KEY.length)).toEqual([...SELF_UPDATE_KEY]);
    expect(selfUpdateQuery.queryKey).toHaveLength(SELF_UPDATE_KEY.length + 1);
  });

  it.each([
    ["nothing runs", IDLE],
    ["a download is done", download("done")],
    ["a download failed", download("failed")],
    ["a download was cancelled", download("cancelled")],
    ["a download was interrupted", download("interrupted")],
  ])("is read once and no more when %s", async (_what, answer) => {
    await watch(answer);
    await advance(60 * 60_000);
    expect(reads).toBe(1);
    expect(seen()).toEqual(answer);
  });

  it.each([
    ["an update", UPDATING],
    ["a download", download("running")],
  ])("is read every 5 seconds while %s runs, and not after", async (_what, running) => {
    await watch(running, running, running, IDLE);
    expect(reads).toBe(1);
    await advance(4999);
    expect(reads).toBe(1);
    await advance(1);
    expect(reads).toBe(2);
    await advance(5000);
    expect(reads).toBe(3);
    await advance(5000);
    expect(reads).toBe(4);
    await advance(60 * 60_000);
    expect(reads).toBe(4);
  });

  it("is not read again on a window focus or a reconnect", async () => {
    await watch(IDLE);
    focusManager.setFocused(false);
    focusManager.setFocused(true);
    onlineManager.setOnline(false);
    onlineManager.setOnline(true);
    await advance(0);
    expect(reads).toBe(1);
  });

  it("is not read again when another section that shows it comes onto the page", async () => {
    await watch(IDLE);
    const second = new QueryObserver(client, selfUpdateQuery).subscribe(() => {});
    await advance(0);
    expect(reads).toBe(1);
    second();
  });
});
