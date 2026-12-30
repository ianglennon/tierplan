// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { describe, expect, it } from "vitest";

import { ServiceActionError } from "@/api/services";
import { editRefusalOf } from "@/features/service-editor/edit-refusal";
import i18n from "@/i18n";

// The sentence of a refused review or apply (UI-SPEC "Shared refusals and failures"). The
// translate function is the real one, so a key that is missing fails here.
const t = (key: string, options?: Record<string, unknown>) =>
  String(i18n.t(key, { ...options, ns: key.split(".")[0] }));

const missing = (...entries: [string, string][]) =>
  new ServiceActionError(
    422,
    "objects_missing",
    new Map(entries),
    undefined,
    entries.map(([location, message]) => ({ location, message })),
  );

const ctx = { environment: "Home", image: "nginx:1" } as const;

describe("editRefusalOf objects_missing", () => {
  it("names a missing secret and no network", () => {
    const r = editRefusalOf(t, missing(["secrets", "db-pass"]), ctx);
    expect(r.message).toBe(
      "The spec names objects that don't exist: secrets db-pass. Create them first, then review again.",
    );
    expect(r.message).not.toContain("networks");
  });

  it("names every missing kind with its names, in the order networks, secrets, configs", () => {
    const r = editRefusalOf(
      t,
      missing(
        ["networks", "front"],
        ["secrets", "db-pass"],
        ["secrets", "api-key"],
        ["configs", "app.conf"],
      ),
      ctx,
    );
    expect(r.message).toBe(
      "The spec names objects that don't exist: networks front; secrets db-pass, api-key; configs app.conf. Create them first, then review again.",
    );
  });

  it("words a create the same way", () => {
    const r = editRefusalOf(t, missing(["configs", "app.conf"]), { ...ctx, action: "create" });
    expect(r.message).toBe(
      "The spec names objects that don't exist: configs app.conf. Create them first, then review again.",
    );
  });
});

describe("editRefusalOf an overlap the swarm refuses", () => {
  it("shows the server's sentence, which names the network and says why", () => {
    const detail =
      "10.77.0.0/25 overlaps swarm network existing (10.77.0.0/24). A swarm can't give two of its networks overlapping subnets, so it can't be created anyway. Choose another subnet.";
    const r = editRefusalOf(
      t,
      new ServiceActionError(422, "subnet_overlap_swarm", new Map(), detail),
      ctx,
    );
    expect(r.message).toBe(detail);
  });
});

describe("editRefusalOf a network the swarm did not allocate", () => {
  it("shows the server's sentence, which names the network and says it was removed", () => {
    const detail =
      "The swarm didn't give network front an address range, so TierPlan removed it again. Its subnet probably overlaps another swarm network, or the swarm's address pools are full. Choose another subnet.";
    const r = editRefusalOf(
      t,
      new ServiceActionError(422, "network_not_allocated", new Map(), detail),
      ctx,
    );
    expect(r.message).toBe(detail);
  });
});

describe("editRefusalOf the own service", () => {
  it("says that TierPlan runs in it, not the server's words and not the stack's", () => {
    const r = editRefusalOf(
      t,
      new ServiceActionError(409, "own_service", new Map(), "Server words."),
      ctx,
    );
    expect(r).toMatchObject({
      message: "TierPlan runs in this service, so it isn't changed from here. Nothing was changed.",
      reload: false,
      made: 0,
      denied: false,
    });
  });
});

describe("editRefusalOf a service a stack owns", () => {
  // The words hold for every stack: also for the one TierPlan runs in, which is not deployed from it.
  it("says to change it where the stack is defined", () => {
    const r = editRefusalOf(t, new ServiceActionError(409, "stack_owned"), ctx);
    expect(r.message).toBe(
      "This service is managed by a stack, so it can't be edited here. Change it where the stack is defined.",
    );
  });
});

describe("editRefusalOf a hidden volume driver option", () => {
  const unmatched = (location: string) =>
    new ServiceActionError(422, "placeholder_unmatched", new Map(), undefined, [
      { location, message: "unmatched" },
    ]);
  const path = "TaskTemplate.ContainerSpec.Mounts[/srv/data].VolumeOptions.DriverConfig.Options[o]";

  it("says which mount has to keep its destination and driver", () => {
    expect(editRefusalOf(t, unmatched(path), ctx).message).toBe(
      "The volume driver option o of the mount at /srv/data is hidden, and there's no value to keep for it. A hidden value is kept only while the mount has the destination and volume driver the service has now. Put them back, or type the value in the Spec tab.",
    );
  });

  it("asks a new service for the value", () => {
    expect(editRefusalOf(t, unmatched(path), { ...ctx, action: "create" }).message).toBe(
      "The volume driver option o of the mount at /srv/data is hidden, and a new service has no value to keep. Type the value in the Spec tab.",
    );
  });

  it("keeps the general words for any other hidden value", () => {
    const env = "TaskTemplate.ContainerSpec.Env[TOKEN]";
    expect(editRefusalOf(t, unmatched(env), ctx).message).toBe(
      `A hidden value in the spec has nothing behind it: ${env} isn't in the service. Type its value or remove it.`,
    );
  });
});
