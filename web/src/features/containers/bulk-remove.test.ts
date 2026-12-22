// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { describe, expect, it } from "vitest";

import type { ContainerRow } from "@/api/resources";
import {
  deployStacks,
  isSent,
  removeDetail,
  removeNote,
  removeReason,
  skipReason,
} from "@/features/containers/bulk-remove";
import i18n from "@/i18n";

// What useT does: the namespace is the key's first segment.
const t = (key: string, options?: Record<string, unknown>) =>
  String(i18n.t(key, { ...options, ns: key.split(".")[0] }));

function row(extra: Partial<ContainerRow> = {}): ContainerRow {
  return {
    node: "node-1",
    nodeId: "n1",
    id: "id-web",
    name: "web",
    state: "exited",
    status: "Exited (0) 3 days ago",
    image: "nginx:1.27",
    created: "2026-10-01T10:00:00Z",
    ports: [],
    isSelf: false,
    ingressOwned: false,
    project: "",
    stack: "",
    tierplanStackId: "",
    service: "",
    health: "none",
    selfKind: "",
    readOnly: false,
    ...extra,
  };
}

describe("isSent", () => {
  it.each(["created", "running", "paused", "restarting", "exited", "dead"] as const)(
    "sends a %s container",
    (state) => {
      expect(isSent(row({ state }))).toBe(true);
    },
  );

  it.each<[string, Partial<ContainerRow>]>([
    ["one being removed", { state: "removing" }],
    ["TierPlan's own server", { isSelf: true }],
    ["an agent", { selfKind: "agent" }],
    ["the update helper", { selfKind: "update_helper" }],
    ["the read-only ingress proxy", { ingressOwned: true }],
    ["a kept one", { kept: true }],
    ["one of a stopped stack", { stackStopped: true }],
  ])("leaves %s out", (_, extra) => {
    expect(isSent(row(extra))).toBe(false);
  });

  it("sends one of a stack that only needs a deploy afterwards", () => {
    expect(isSent(row({ stackNeedsDeploy: true }))).toBe(true);
  });
});

describe("removeNote", () => {
  it.each<[string, Partial<ContainerRow>, string | undefined]>([
    ["TierPlan's own", { selfKind: "agent" }, "Skipped: TierPlan's own"],
    ["the ingress proxy", { ingressOwned: true }, "Skipped: TierPlan's own"],
    ["the update helper", { selfKind: "update_helper" }, "Skipped: update helper"],
    ["a kept one", { kept: true }, "Skipped: kept"],
    ["a stopped stack's", { stackStopped: true }, "Skipped: stack is stopped"],
    ["one being removed", { state: "removing" }, "Skipped: already being removed"],
    ["a running one", { state: "running" }, "Running. Needs Force."],
    ["a paused one", { state: "paused" }, "Running. Needs Force."],
    ["a stopped task", { service: "web" }, "Task of service web"],
    ["a running task", { state: "running", service: "web" }, "Running. Needs Force."],
    ["a stopped one of a project", { project: "blog" }, undefined],
    ["a plain stopped one", {}, undefined],
  ])("words %s", (_, extra, want) => {
    expect(removeNote(t, row(extra))).toBe(want);
  });

  it("gives a skipped row its skip note only", () => {
    expect(removeNote(t, row({ state: "running", service: "web", kept: true }))).toBe(
      "Skipped: kept",
    );
  });
});

describe("removeDetail", () => {
  it("names a TierPlan stack with Docker's status text", () => {
    const got = removeDetail(
      t,
      row({ project: "shop", tierplanStackId: "s1", status: "Exited (137) 2 hours ago" }),
    );
    expect(got).toBe("Stack shop · Exited (137) 2 hours ago");
  });

  it("names a swarm stack", () => {
    expect(removeDetail(t, row({ stack: "shop" }))).toBe("Stack shop · Exited (0) 3 days ago");
  });

  it("names a compose project TierPlan does not manage", () => {
    expect(removeDetail(t, row({ project: "blog" }))).toBe("Project blog · Exited (0) 3 days ago");
  });

  it.each<Partial<ContainerRow>>([{ stackStopped: true }, { stackNeedsDeploy: true }])(
    "calls it a stack when the server says so (%o)",
    (flag) => {
      expect(removeDetail(t, row({ project: "shop", ...flag }))).toBe(
        "Stack shop · Exited (0) 3 days ago",
      );
    },
  );

  it("is the status alone for a container of neither", () => {
    expect(removeDetail(t, row({ state: "dead", status: "Dead" }))).toBe("Dead");
  });

  it("does not leave a separator hanging without a status", () => {
    expect(removeDetail(t, row({ project: "blog", status: "" }))).toBe("Project blog");
  });
});

describe("deployStacks", () => {
  it("names each stack that needs a deploy once, in the order shown", () => {
    const rows = [
      row({ project: "shop", stackNeedsDeploy: true }),
      row({ project: "blog" }),
      row({ project: "wiki", stackNeedsDeploy: true }),
      row({ project: "shop", stackNeedsDeploy: true }),
      row({ project: "old", stackStopped: true }),
    ];
    expect(deployStacks(rows)).toEqual(["shop", "wiki"]);
  });
});

const OWN = "One of TierPlan's own containers. It isn't removed in bulk.";
const HELPER = "TierPlan's update helper. It isn't removed in bulk.";
const KEPT =
  "Kept by the tierplan.keep label or from the Janitor page. You can still remove it on its own.";
const STOPPED = "Stack shop is stopped and Start needs this container.";

describe("removeReason", () => {
  const shop = row({ project: "shop", tierplanStackId: "s1" });

  it.each([
    ["own_container", OWN],
    ["kept", KEPT],
    ["stack_stopped", STOPPED],
    [
      "update_in_progress",
      "It's part of an image update that hasn't finished. Try again when the update finishes.",
    ],
    ["container_running", "It's running now, so it was left alone."],
    ["cannot_tell", "TierPlan couldn't check whether it can go, so it was kept. Try again."],
  ] as const)("words %s", (code, want) => {
    expect(removeReason(t, shop, code)).toBe(want);
  });

  it("words own_container as the update helper's when the row is the helper", () => {
    expect(removeReason(t, row({ selfKind: "update_helper" }), "own_container")).toBe(HELPER);
  });

  it.each(["node_unreachable", "not_found", "action_failed", undefined] as const)(
    "leaves %s to the words every action shares",
    (code) => {
      expect(removeReason(t, shop, code)).toBeUndefined();
    },
  );
});

describe("skipReason", () => {
  it.each<[string, Partial<ContainerRow>, string]>([
    ["TierPlan's own", { selfKind: "scanner" }, OWN],
    ["the update helper", { selfKind: "update_helper" }, HELPER],
    ["a kept one", { kept: true }, KEPT],
    ["a stopped stack's", { project: "shop", stackStopped: true }, STOPPED],
    ["one being removed", { state: "removing" }, "It's already being removed."],
    [
      "the ingress proxy",
      { ingressOwned: true },
      "TierPlan's ingress proxy for this host. Switch ingress off to remove it.",
    ],
  ])("words %s", (_, extra, want) => {
    expect(skipReason(t, row(extra))).toBe(want);
  });
});
