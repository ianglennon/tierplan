// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { describe, expect, it } from "vitest";

import { firstHeld, type Held, heldFull, heldNote, heldShort } from "@/features/images/held-reason";
import i18n from "@/i18n";
import { formatClock } from "@/lib/format";

// What useT does: the namespace is the key's first segment.
const t = (key: string, options?: Record<string, unknown>) =>
  String(i18n.t(key, { ...options, ns: key.split(".")[0] }));

type User = NonNullable<Held["users"]>[number];

const users = (kind: User["kind"], ...names: string[]): User[] =>
  names.map((name) => ({ kind, name }));

const UNTIL = "2026-12-22T14:30:00Z";
const AT = formatClock(UNTIL) as string;

const RECORDS = [
  "Can't tell if it's used",
  "TierPlan couldn't check whether it can go, so it was kept. Try again.",
] as const;

// One row per case of the UI spec's reason table: what the server sends, the short words
// and the full ones.
const CASES: [string, Held, string, string][] = [
  [
    "one container",
    { code: "image_in_use", users: users("container", "web-1"), userCount: 1 },
    "Used by a container",
    "Used by container web-1. Remove the container first.",
  ],
  [
    "three containers",
    { code: "image_in_use", users: users("container", "web-1", "web-2", "web-3"), userCount: 3 },
    "Used by a container",
    "Used by container web-1 and 2 more. Remove them first.",
  ],
  [
    "more containers than the server lists",
    { code: "image_in_use", users: users("container", "a", "b", "c", "d", "e"), userCount: 7 },
    "Used by a container",
    "Used by container a and 6 more. Remove them first.",
  ],
  [
    "one service",
    { code: "image_in_use", users: users("service", "api"), userCount: 1 },
    "Used by a service",
    "Used by service api. Change or remove the service first.",
  ],
  [
    "two services",
    { code: "image_in_use", users: users("service", "api", "web"), userCount: 2 },
    "Used by a service",
    "Used by service api and 1 more. Change or remove them first.",
  ],
  [
    "the previous version of a service",
    { code: "image_in_use", users: users("previous_service", "web"), userCount: 1 },
    "Previous version of service web",
    "Service web needs it to roll back. It's freed when the service is updated again.",
  ],
  [
    "the previous version of two services",
    { code: "image_in_use", users: users("previous_service", "web", "worker"), userCount: 2 },
    "Previous version of service web +1",
    "Service web and 1 more need it to roll back. It's freed when they are updated again.",
  ],
  [
    "a scan",
    { code: "image_in_use", users: users("scan", ""), userCount: 1 },
    "Being scanned",
    "A vulnerability scan is reading it. Try again when the scan finishes.",
  ],
  [
    "one stack",
    { code: "named_by_stack", users: users("stack", "shop"), userCount: 1 },
    "Named by stack shop",
    "Stack shop names it. Take it out of the stack and deploy to free it.",
  ],
  [
    "two stacks",
    { code: "named_by_stack", users: users("stack", "shop", "blog"), userCount: 2 },
    "Named by stack shop +1",
    "Stack shop and 1 more name it. Take it out of them and deploy to free it.",
  ],
  [
    "three stacks",
    { code: "named_by_stack", users: users("stack", "shop", "blog", "wiki"), userCount: 3 },
    "Named by stack shop +2",
    "Stack shop and 2 more name it. Take it out of them and deploy to free it.",
  ],
  [
    "kept by its label",
    { code: "kept", source: "label" },
    "Kept",
    "Kept by the label tierplan.keep=true. You can still remove it on its own.",
  ],
  [
    "kept on the Janitor page",
    { code: "kept", source: "janitor" },
    "Kept",
    "Kept on the Janitor page. Choose Stop keeping there to free it.",
  ],
  [
    "kept for a rollback",
    { code: "kept", source: "records" },
    "Kept",
    "Kept for a rollback, so it wasn't deleted.",
  ],
  [
    "too new, with a time",
    { code: "recently_pulled", until: UNTIL },
    `Deletable after ${AT}`,
    `Pulled, tagged or first seen under an hour ago. Deletable after ${AT}.`,
  ],
  [
    "too new, without a time",
    { code: "recently_pulled" },
    "Too new to delete",
    "TierPlan has only just seen it. Try again in an hour.",
  ],
  [
    "too new, with a time that cannot be read",
    { code: "recently_pulled", until: "soon" },
    "Too new to delete",
    "TierPlan has only just seen it. Try again in an hour.",
  ],
  [
    "can't tell, a stack",
    { code: "cannot_tell", source: "stack", users: users("stack", "shop"), userCount: 1 },
    "Can't tell if it's used",
    "Can't tell: the compose file of stack shop can't be read. Fix it, then try again.",
  ],
  [
    "can't tell, two stacks",
    { code: "cannot_tell", source: "stack", users: users("stack", "shop", "blog"), userCount: 2 },
    "Can't tell if it's used",
    "Can't tell: the compose files of stack shop and 1 more can't be read. Fix them, then try again.",
  ],
  [
    "can't tell, the services",
    { code: "cannot_tell", source: "services" },
    "Can't tell if it's used",
    "Can't tell which services use it, because no swarm manager has answered. Try again when one is connected.",
  ],
  [
    "can't tell, the containers",
    { code: "cannot_tell", source: "containers" },
    "Can't tell if it's used",
    "Can't tell: TierPlan couldn't read the containers on node-1. Try again when it's back.",
  ],
  ["can't tell, TierPlan's records", { code: "cannot_tell", source: "records" }, ...RECORDS],
  ["a code from a newer server", { code: "held_by_magic" as Held["code"] }, ...RECORDS],
  [
    "a source from a newer server",
    { code: "cannot_tell", source: "weather" as Held["source"] },
    ...RECORDS,
  ],
  ["a keep from a newer source", { code: "kept", source: "weather" as Held["source"] }, ...RECORDS],
  [
    "a kind of user from a newer server",
    { code: "image_in_use", users: users("robot" as User["kind"], "r2"), userCount: 1 },
    ...RECORDS,
  ],
  [
    "in use with nothing found to name",
    { code: "image_in_use", users: null },
    "In use",
    "Something is using it, so it was kept.",
  ],
  [
    "a name gained while being removed",
    { code: "name_added" },
    "It got a new name while being deleted, so it was kept. Some older names may already be gone.",
    "It got a new name while being deleted, so it was kept. Some older names may already be gone.",
  ],
  ["already gone", { code: "not_found" }, "It's already gone.", "It's already gone."],
];

describe("the words of a block", () => {
  it.each(CASES)("words %s", (_name, held, short, full) => {
    expect(heldShort(t, held)).toBe(short);
    expect(heldFull(t, held, "node-1")).toBe(full);
  });

  it("starts a skipped note's reason with a lower-case letter", () => {
    expect(heldNote(t, { code: "named_by_stack", users: users("stack", "Shop") })).toBe(
      "Skipped: named by stack Shop",
    );
    expect(heldNote(t, { code: "recently_pulled", until: UNTIL })).toBe(
      `Skipped: deletable after ${AT}`,
    );
  });

  it("counts the users it is sent when the server gives no count", () => {
    const held: Held = { code: "named_by_stack", users: users("stack", "shop", "blog") };
    expect(heldShort(t, held)).toBe("Named by stack shop +1");
  });
});

describe("the reason of a row", () => {
  const stack: Held = { code: "named_by_stack", users: users("stack", "shop"), userCount: 1 };
  const container: Held = { code: "image_in_use", users: users("container", "web-1") };
  const node = (name: string, blocked?: Held) => ({ name, blocked });

  it("is the first of D-01's order, with its node", () => {
    expect(firstHeld({ nodes: [node("node-1", stack), node("node-2", container)] })).toEqual({
      held: container,
      node: "node-2",
    });
  });

  // Every block, in the order the server judges them: of each pair the earlier one wins
  // wherever it stands in the row.
  const ORDER: Held[] = [
    container,
    { code: "cannot_tell", source: "containers" },
    { code: "image_in_use", users: users("previous_service", "web") },
    { code: "cannot_tell", source: "services" },
    stack,
    { code: "cannot_tell", source: "stack", users: users("stack", "blog") },
    { code: "kept", source: "label" },
    { code: "recently_pulled" },
    { code: "cannot_tell", source: "records" },
  ];
  it.each(ORDER.slice(1).map((later, i) => [i, ORDER[i] as Held, later] as const))(
    "puts block %i before the next",
    (_i, earlier, later) => {
      const row = { nodes: [node("late", later), node("early", earlier)] };
      expect(firstHeld(row)?.node).toBe("early");
    },
  );

  it("is the first node's of two alike", () => {
    expect(firstHeld({ nodes: [node("node-1", stack), node("node-2", stack)] })?.node).toBe(
      "node-1",
    );
  });

  it("skips a copy nothing holds, and is nothing where no copy is held", () => {
    expect(firstHeld({ nodes: [node("node-1"), node("node-2", stack)] })?.node).toBe("node-2");
    expect(firstHeld({ nodes: [node("node-1")] })).toBeUndefined();
    expect(firstHeld({ nodes: null })).toBeUndefined();
  });
});
