// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import type { components } from "@/api/schema";
import { formatClock } from "@/lib/format";

type Translate = (key: string, options?: Record<string, unknown>) => string;

type Result = components["schemas"]["ImageRemoveResult"];

// Why an image copy is kept: the part a node's block in the list (ImageBlockBody) and the
// answer about one target of a delete (ImageRemoveResult) share. The words are all made
// here from these fields (D-08), so no sentence of the server's is shown for them.
export type Held = Pick<Result, "code" | "users" | "userCount" | "source" | "until">;

// Which row of the UI spec's reason table a block is, the values its words take, and its
// place in the order the server judges by (D-01). Where something was found and where it
// could not be read are two cases of one rule, the found one first.
interface Case {
  short: string;
  full: string;
  rank: number;
  values: Record<string, unknown>;
}

function caseOf(held: Held): Case {
  const users = held.users ?? [];
  const first = users[0];
  const count = held.userCount ?? users.length;
  const values = { count, name: first?.name ?? "", more: count - 1 };
  const as = (rank: number, short: string, full = short): Case => ({
    short: `images.held.short.${short}`,
    full: `images.held.full.${full}`,
    rank,
    values,
  });
  // A name gained and an image already gone are answers to a delete only: they have one
  // sentence, which serves as both forms.
  const only = (key: string): Case => ({
    short: `images.held.full.${key}`,
    full: `images.held.full.${key}`,
    rank: 6,
    values,
  });
  // What a newer server might send reads as this: the copy was kept, and that much is true.
  const unknown = as(6, "cannotTell", "cannotTellRecords");

  switch (held.code) {
    case "image_in_use":
      // The engine refused it and no container of it was found.
      if (!first) return as(1, "inUse");
      switch (first.kind) {
        case "container":
          return as(1, "container");
        case "scan":
          return as(1, "scan");
        case "service":
          return as(2, "service");
        case "previous_service":
          return as(2, "previousService");
        default:
          return unknown;
      }
    case "named_by_stack":
      return as(3, "stack");
    case "kept":
      switch (held.source) {
        case "label":
          return as(4, "kept", "keptLabel");
        case "janitor":
          return as(4, "kept", "keptJanitor");
        case "records":
          return as(4, "kept", "keptRecords");
        default:
          return unknown;
      }
    case "recently_pulled": {
      const time = formatClock(held.until);
      if (!time) return as(5, "recentNoTime");
      return { ...as(5, "recent"), values: { ...values, time } };
    }
    case "cannot_tell":
      switch (held.source) {
        case "containers":
          return as(1.5, "cannotTell", "cannotTellContainers");
        case "services":
          return as(2.5, "cannotTell", "cannotTellServices");
        case "stack":
          return first ? as(3.5, "cannotTell", "cannotTellStack") : unknown;
        default:
          return unknown;
      }
    case "name_added":
      return only("nameAdded");
    case "not_found":
      return only("notFound");
    default:
      return unknown;
  }
}

// heldShort is the reason in a row: "Named by stack shop +2".
export function heldShort(t: Translate, held: Held): string {
  const { short, values } = caseOf(held);
  return t(short, values);
}

// heldFull is the reason in a tooltip and in results: the whole sentence, with what to do
// about it. node is the node the copy is on.
export function heldFull(t: Translate, held: Held, node: string): string {
  const { full, values } = caseOf(held);
  return t(full, { ...values, node });
}

// heldNote is the note of a copy a dialog does not send: "Skipped: used by a container".
export function heldNote(t: Translate, held: Held): string {
  const short = heldShort(t, held);
  return t("images.held.note", { reason: short.charAt(0).toLowerCase() + short.slice(1) });
}

// firstHeld is the reason a row shows when its nodes are held for different ones (D-13):
// the first in D-01's order, with its node; of two alike, the first node's. Undefined for a
// row with no held copy.
export function firstHeld<B extends Held>(row: {
  nodes: readonly { name: string; blocked?: B | undefined }[] | null;
}): { held: B; node: string } | undefined {
  let found: { held: B; node: string; rank: number } | undefined;
  for (const n of row.nodes ?? []) {
    if (!n.blocked) continue;
    const { rank } = caseOf(n.blocked);
    if (!found || rank < found.rank) found = { held: n.blocked, node: n.name, rank };
  }
  return found && { held: found.held, node: found.node };
}
