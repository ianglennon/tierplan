// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// A list answers at most 500 rows, so this is 100,000 of them: far past any real list, and
// an end for one that never says it is complete.
const MAX_PAGES = 200;

// everyPage reads a capped list to its end (D-12). It asks for one page after another,
// moving the offset by the number of items each had, and keeps the first item of each key. A
// read that stopped half way is never taken for the whole list: a page that fails rejects,
// and so does a list still truncated after MAX_PAGES. An empty page ends the list.
//
// Paging by offset is not a snapshot of a list that changes between two reads. One that grows
// can show an item twice, which the key drops. One that shrinks before the offset moves an
// item back over a page boundary, and that item is never read: the answer can be short.
export async function everyPage<T>(
  read: (offset: number) => Promise<{ items: T[] | null; truncated: boolean }>,
  keyOf: (item: T) => string,
): Promise<T[]> {
  const found = new Map<string, T>();
  let offset = 0;
  for (let page = 0; page < MAX_PAGES; page++) {
    const { items, truncated } = await read(offset);
    for (const item of items ?? []) {
      const key = keyOf(item);
      if (!found.has(key)) found.set(key, item);
    }
    if (!truncated || !items?.length) return [...found.values()];
    offset += items.length;
  }
  throw new Error(`the list is still truncated after ${MAX_PAGES} pages`);
}
