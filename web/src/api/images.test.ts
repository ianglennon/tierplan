// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { ImageRemoveError, removeImages } from "@/api/images";

// The client of a bulk delete: its chunks, its bulk ID, its progress and the lock's refusal
// (plan 48-20, D-10, D-17).

const ENV = "e1";
const BULK = "0198f8d0-4c2a-7000-8000-000000000002";

interface Sent {
  bulkId?: string;
  scope?: string;
  targets: { nodeId: string; imageId: string }[];
}

let sent: Sent[];
let answer: (req: Sent, call: number) => Response;

const doneAll = (req: Sent) =>
  Response.json({
    ...(req.bulkId ? { bulkId: req.bulkId } : {}),
    results: req.targets.map((t) => ({ ...t, result: "done" })),
  });

const locked = () =>
  Response.json(
    {
      type: "operation_locked",
      status: 409,
      detail: "shop is deploying.",
      errors: [
        { location: "stack", message: "shop" },
        { location: "started", message: "2026-12-22T10:00:00Z" },
      ],
    },
    { status: 409 },
  );

const targets = (n: number) =>
  Array.from({ length: n }, (_, i) => ({ nodeId: "n1", imageId: `sha256:${i}` }));

beforeEach(() => {
  sent = [];
  answer = doneAll;
  setCsrfToken(null);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      if (new URL(req.url).pathname !== `/api/env/${ENV}/images/remove`) {
        return Response.json({}, { status: 404 });
      }
      const body = (await req.clone().json()) as Sent;
      sent.push(body);
      return answer(body, sent.length);
    }),
  );
});

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("removeImages", () => {
  it("puts the given bulk ID and scope on every chunk, the first included", async () => {
    const results = await removeImages(ENV, targets(60), { scope: "unused", bulkId: BULK });
    expect(sent.map((s) => s.targets.length)).toEqual([25, 25, 10]);
    expect(sent.map((s) => s.bulkId)).toEqual([BULK, BULK, BULK]);
    expect(sent.map((s) => s.scope)).toEqual(["unused", "unused", "unused"]);
    expect(results).toHaveLength(60);
    expect(results.bulkId).toBe(BULK);
  });

  it("sends a given bulk ID for a single target too", async () => {
    await removeImages(ENV, targets(1), { bulkId: BULK });
    expect(sent[0]?.bulkId).toBe(BULK);
  });

  it("without options sends no scope, and the server's bulk ID on the later chunks", async () => {
    answer = (req) =>
      Response.json({
        bulkId: BULK,
        results: req.targets.map((t) => ({ ...t, result: "done" })),
      });
    await removeImages(ENV, targets(30));
    expect(sent.map((s) => s.bulkId)).toEqual([undefined, BULK]);
    expect(sent.every((s) => !("scope" in s))).toBe(true);
  });

  it("says how many targets are answered after each chunk", async () => {
    const done: number[] = [];
    await removeImages(ENV, targets(60), { onProgress: (n) => done.push(n) });
    expect(done).toEqual([25, 50, 60]);
  });

  it("throws the lock's refusal of the first chunk with the holder's fields", async () => {
    answer = locked;
    const err = await removeImages(ENV, targets(30), { scope: "unused" }).catch((e) => e);
    expect(err).toBeInstanceOf(ImageRemoveError);
    expect((err as ImageRemoveError).operationLocked).toBe(true);
    expect((err as ImageRemoveError).fieldOf("stack")).toBe("shop");
    expect((err as ImageRemoveError).fieldOf("job")).toBe("");
    expect(sent).toHaveLength(1);
  });

  it("answers the targets of a later locked chunk as failed and locked, the others standing", async () => {
    answer = (req, call) => (call === 2 ? locked() : doneAll(req));
    const done: number[] = [];
    const results = await removeImages(ENV, targets(60), {
      scope: "unused",
      bulkId: BULK,
      onProgress: (n) => done.push(n),
    });
    expect(results.slice(0, 25).every((r) => r.result === "done" && !r.locked)).toBe(true);
    expect(results.slice(25, 50).every((r) => r.result === "failed" && r.locked)).toBe(true);
    // Each chunk takes the lock on its own, so the next one is still asked.
    expect(results.slice(50).every((r) => r.result === "done")).toBe(true);
    expect(results.map((r) => r.imageId)).toEqual(targets(60).map((t) => t.imageId));
    expect(done).toEqual([25, 50, 60]);
  });

  it("does not call a later chunk locked when it was refused for another reason", async () => {
    answer = (req, call) =>
      call === 2
        ? Response.json({ type: "operation_locked", status: 500 }, { status: 500 })
        : doneAll(req);
    const results = await removeImages(ENV, targets(30), { scope: "unused" });
    expect(results.slice(25).every((r) => r.result === "failed" && !r.locked)).toBe(true);
  });
});
