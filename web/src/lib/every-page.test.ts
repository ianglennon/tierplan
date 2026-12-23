// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { describe, expect, it, vi } from "vitest";

import { everyPage } from "@/lib/every-page";

const span = (from: number, count: number) => Array.from({ length: count }, (_, i) => from + i);
const key = (n: number) => String(n);

// The reader of a list of pages, which records the offsets it is asked for.
function reader(pages: { items: number[] | null; truncated: boolean }[]) {
  let at = 0;
  return vi.fn(async (_offset: number) => {
    const page = pages[at++];
    if (!page) throw new Error("asked past the last page");
    return page;
  });
}

const offsets = (read: ReturnType<typeof reader>) => read.mock.calls.map(([offset]) => offset);

describe("everyPage", () => {
  it("answers every item of three pages, asking for one after another", async () => {
    const read = reader([
      { items: span(0, 500), truncated: true },
      { items: span(500, 500), truncated: true },
      { items: span(1000, 203), truncated: false },
    ]);
    const items = await everyPage(read, key);
    expect(items).toEqual(span(0, 1203));
    expect(offsets(read)).toEqual([0, 500, 1000]);
  });

  it("keeps an item that is on two pages once, the first one read", async () => {
    const pages = [
      {
        items: [
          { id: "a", page: 1 },
          { id: "b", page: 1 },
        ],
        truncated: true,
      },
      {
        items: [
          { id: "b", page: 2 },
          { id: "c", page: 2 },
        ],
        truncated: false,
      },
    ];
    let at = 0;
    const read = vi.fn(async (_offset: number) => pages[at++] as (typeof pages)[number]);
    expect(await everyPage(read, (i) => i.id)).toEqual([
      { id: "a", page: 1 },
      { id: "b", page: 1 },
      { id: "c", page: 2 },
    ]);
    // The offset follows the items the page had, not the ones kept.
    expect(read.mock.calls.map(([offset]) => offset)).toEqual([0, 2]);
  });

  it("rejects and gives nothing when a later page fails", async () => {
    const failure = new Error("503");
    let at = 0;
    const read = async () => {
      if (at++ === 0) return { items: span(0, 500), truncated: true };
      throw failure;
    };
    await expect(everyPage(read, key)).rejects.toBe(failure);
  });

  it("ends at an empty page", async () => {
    const read = reader([
      { items: span(0, 500), truncated: true },
      { items: [], truncated: true },
    ]);
    expect(await everyPage(read, key)).toEqual(span(0, 500));
    expect(offsets(read)).toEqual([0, 500]);
  });

  it("takes a page with no items at all as an empty one", async () => {
    const read = reader([{ items: null, truncated: false }]);
    expect(await everyPage(read, key)).toEqual([]);
  });

  it("asks for 200 pages at most and then fails, rather than answer a part", async () => {
    const read = vi.fn(async (offset: number) => ({ items: [offset], truncated: true }));
    await expect(everyPage(read, key)).rejects.toThrow();
    expect(read).toHaveBeenCalledTimes(200);
  });

  it("answers a list whose 200th page is its last", async () => {
    const read = vi.fn(async (offset: number) => ({ items: [offset], truncated: offset < 199 }));
    expect(await everyPage(read, key)).toHaveLength(200);
  });
});
