// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { ActionRequestError, readContainersPage, runBulk } from "@/api/containers";
import { ContainersLoadError } from "@/api/resources";

interface Sent {
  path: string;
  body: { targets: { id: string }[]; bulkId?: string; [k: string]: unknown };
}

let sent: Sent[];
let answer: (n: number, req: Sent) => Response;

const targets = (n: number) => Array.from({ length: n }, (_, i) => ({ nodeId: "n1", id: `c${i}` }));

beforeEach(() => {
  sent = [];
  setCsrfToken(null);
  answer = (_n, req) =>
    Response.json({
      bulkId: "018f0000-0000-7000-8000-000000000001",
      results: req.body.targets.map((t) => ({
        nodeId: "n1",
        id: t.id,
        name: t.id,
        result: "done",
      })),
    });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const entry: Sent = { path: new URL(req.url).pathname, body: await req.clone().json() };
      sent.push(entry);
      return answer(sent.length, entry);
    }),
  );
});

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("runBulk", () => {
  it("sends 30 targets as 25 then 5, the second carrying the bulk ID the first was answered with", async () => {
    const results = await runBulk("e1", { kind: "action", action: "stop" }, targets(30));
    expect(sent.map((s) => s.body.targets.length)).toEqual([25, 5]);
    expect(sent[0]?.body.bulkId).toBeUndefined();
    expect(sent[1]?.body.bulkId).toBe("018f0000-0000-7000-8000-000000000001");
    expect(sent.every((s) => s.path === "/api/env/e1/containers/actions")).toBe(true);
    expect(results.map((r) => r.id)).toEqual(targets(30).map((t) => t.id));
    // The ID the server grouped the audit rows under comes back with the results,
    // for the link to the audit log (D-14).
    expect(results.bulkId).toBe("018f0000-0000-7000-8000-000000000001");
  });

  it("sends 25 or fewer in one request with no bulk ID", async () => {
    await runBulk("e1", { kind: "action", action: "start" }, targets(25));
    expect(sent).toHaveLength(1);
    expect(sent[0]?.body.bulkId).toBeUndefined();
  });

  it("puts a bulk ID it is given on every chunk, the first included", async () => {
    const own = "018f0000-0000-7000-8000-0000000000aa";
    const results = await runBulk(
      "e1",
      { kind: "remove", force: false, removeVolumes: false },
      targets(30),
      own,
    );
    expect(sent.map((s) => s.body.bulkId)).toEqual([own, own]);
    expect(results.bulkId).toBe(own);
  });

  it("sends a bulk ID it is given with a single target", async () => {
    const own = "018f0000-0000-7000-8000-0000000000aa";
    await runBulk("e1", { kind: "remove", force: false, removeVolumes: false }, targets(1), own);
    expect(sent[0]?.body.bulkId).toBe(own);
  });

  it("sends a remove to the remove route with its options", async () => {
    await runBulk("e1", { kind: "remove", force: true, removeVolumes: false }, targets(2));
    expect(sent[0]?.path).toBe("/api/env/e1/containers/remove");
    expect(sent[0]?.body).toMatchObject({ force: true, removeVolumes: false });
  });

  it("throws when the first chunk is refused as a whole, and keeps the problem type", async () => {
    answer = () => Response.json({ status: 422, type: "confirmation_required" }, { status: 422 });
    const err = await runBulk("e1", { kind: "action", action: "stop" }, targets(30)).catch(
      (e) => e,
    );
    expect(err).toBeInstanceOf(ActionRequestError);
    expect((err as ActionRequestError).status).toBe(422);
    expect((err as ActionRequestError).type).toBe("confirmation_required");
    expect(sent).toHaveLength(1);
  });

  it("answers the targets of a later chunk that is refused as failed and keeps the earlier results", async () => {
    answer = (n, req) =>
      n === 1
        ? Response.json({
            bulkId: "018f0000-0000-7000-8000-000000000001",
            results: req.body.targets.map((t) => ({
              nodeId: "n1",
              id: t.id,
              name: t.id,
              result: "done",
            })),
          })
        : Response.json({ status: 500 }, { status: 500 });
    const results = await runBulk("e1", { kind: "action", action: "stop" }, targets(30));
    expect(results).toHaveLength(30);
    expect(results.slice(0, 25).every((r) => r.result === "done")).toBe(true);
    expect(results.slice(25).every((r) => r.result === "failed")).toBe(true);
  });
});

describe("readContainersPage", () => {
  let asked: URL[];
  let respond: () => Response;

  beforeEach(() => {
    asked = [];
    respond = () => Response.json({ items: [], truncated: false });
    vi.stubGlobal(
      "fetch",
      vi.fn(async (req: Request) => {
        asked.push(new URL(req.url));
        return respond();
      }),
    );
  });

  it("asks for the page at the offset with the filters it was given", async () => {
    await readContainersPage(
      "e1",
      { node: "n two", q: "shop", status: "exited,running", updates: "available" },
      500,
    );
    expect(asked[0]?.pathname).toBe("/api/env/e1/containers");
    expect(Object.fromEntries(asked[0]?.searchParams ?? [])).toEqual({
      node: "n two",
      q: "shop",
      status: "exited,running",
      updates: "available",
      offset: "500",
    });
  });

  it("leaves out the filters that are not set", async () => {
    await readContainersPage("e1", { q: "" }, 0);
    expect(Object.fromEntries(asked[0]?.searchParams ?? [])).toEqual({ offset: "0" });
  });

  it("throws ContainersLoadError, with the problem's type, when refused", async () => {
    respond = () =>
      Response.json(
        { type: "update_checks_unavailable", title: "x", status: 503 },
        { status: 503 },
      );
    const read = readContainersPage("e1", {}, 500);
    await expect(read).rejects.toBeInstanceOf(ContainersLoadError);
    await expect(read).rejects.toMatchObject({ status: 503, type: "update_checks_unavailable" });
  });
});
