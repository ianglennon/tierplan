// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { queryClient } from "@/api/query-client";
import type { RolloutPlan } from "@/api/rollout";
import { TooltipProvider } from "@/components/ui/tooltip";
import { UpdateDialog } from "@/features/settings/update-dialog";
import { WhatElseGetsUpdated } from "@/features/settings/update-rest";
import "@/i18n";
import { resetUpdatingForTests } from "@/lib/updating";
import { makeMe } from "@/test-me";
import { settled } from "@/test-settle";

// What else an update covers, told before the click (FLEET-01, FLEET-02; D-08, D-10, D-19; the UI spec's "What else
// gets updated"). Its sentences are written out in full.

type Environment = RolloutPlan["environments"][number];

const environmentOf = (name: string, over: Partial<Environment> = {}): Environment => ({
  id: `id-${name}`,
  name,
  servesTierplan: false,
  proxyNodes: 0,
  vip: false,
  vipSingleNode: false,
  agentNodes: 0,
  ...over,
});

const planOf = (over: Partial<RolloutPlan> = {}): RolloutPlan => ({
  environments: [],
  skipped: [],
  manual: [],
  ...over,
});

const INTRO =
  "After TierPlan itself, in this order. Each step is checked before the next one starts. If something fails, it's rolled back where possible, the update stops and TierPlan asks you what to do.";
const PROXIES = "Proxies and virtual IPs, one environment at a time";
const AGENTS = "Agents and scanner, up to two environments at a time";
const NOTHING_HERE = "Nothing to update here.";
const NOTHING = "There are no proxies or agents to update. Only TierPlan itself changes.";
const SINGLE =
  "Only one node can hold this virtual IP. The address is unreachable for a few seconds while it updates.";
const SERVES =
  "This environment serves TierPlan, so it goes last. This page can be away for a moment.";
const MANUAL_INTRO =
  "TierPlan can't update these. Run each command yourself, after TierPlan itself has been updated.";
const AS_OF_NOW = "This is how things stand now. TierPlan checks again before each step.";
const LOADING = "Working out what else gets updated… This can take up to 30 seconds.";
const FAILED = "Couldn't work out what else gets updated. Choose Check again.";

afterEach(() => cleanup());

const block = () => document.querySelector<HTMLElement>('[data-slot="update-rest"]') as HTMLElement;
function draw(plan: RolloutPlan | undefined, over: { failed?: boolean; reading?: boolean } = {}) {
  const onAgain = vi.fn();
  render(
    <WhatElseGetsUpdated
      plan={plan}
      failed={over.failed ?? false}
      reading={over.reading ?? false}
      onAgain={onAgain}
    />,
  );
  return onAgain;
}

const h3 = () => Array.from(block().querySelectorAll("h3"), (h) => h.textContent);
const h4 = () => Array.from(block().querySelectorAll("h4"), (h) => h.textContent);
// The items under a heading, each as its lines.
const under = (heading: string) => {
  const section = within(block()).getByRole("heading", { name: heading })
    .parentElement as HTMLElement;
  return Array.from(section.querySelectorAll("ul > li"), (li) =>
    Array.from(li.querySelectorAll(":scope > p"), (p) => p.textContent),
  );
};
const trigger = (name: string) => within(block()).queryByRole("button", { name });

describe("the two steps", () => {
  it("stand under the heading with the intro, each in the order it is worked through, and the closing line", () => {
    draw(
      planOf({
        environments: [
          environmentOf("Zulu", { proxyNodes: 1, agentNodes: 1 }),
          environmentOf("Alpha", { proxyNodes: 3, agentNodes: 2 }),
          environmentOf("mike", { agentNodes: 3 }),
        ],
      }),
    );
    expect(h3()).toEqual(["What else gets updated"]);
    expect(h4()).toEqual([PROXIES, AGENTS]);
    expect(under(PROXIES)).toEqual([
      ["Zulu", "Proxy on 1 node"],
      ["Alpha", "Proxy on 3 nodes"],
    ]);
    // Agents go by name, whichever environment's proxy goes last.
    expect(under(AGENTS)).toEqual([
      ["Alpha", "Agents on 2 nodes"],
      ["mike", "Agents on 3 nodes"],
      ["Zulu", "Agents on 1 node"],
    ]);
    const text = block().textContent ?? "";
    expect(text.indexOf(INTRO)).toBeGreaterThan(-1);
    expect(text.indexOf(INTRO)).toBeLessThan(text.indexOf(PROXIES));
    expect(text.endsWith(AS_OF_NOW)).toBe(true);
  });

  it.each([
    ["a proxy on one node", { proxyNodes: 1 }, "Proxy on 1 node"],
    ["a proxy on many", { proxyNodes: 4 }, "Proxy on 4 nodes"],
    [
      "a proxy and a virtual IP on one node",
      { proxyNodes: 1, vip: true },
      "Proxy and virtual IP on 1 node",
    ],
    [
      "a proxy and a virtual IP on many",
      { proxyNodes: 2, vip: true },
      "Proxy and virtual IP on 2 nodes",
    ],
    ["a virtual IP alone", { vip: true }, "Virtual IP"],
  ])("say of %s", (_name, over, line) => {
    draw(planOf({ environments: [environmentOf("Alpha", over)] }));
    expect(under(PROXIES)).toEqual([["Alpha", line]]);
    expect(block().textContent).not.toContain("Agents on");
  });

  it("name the environment that serves TierPlan and the virtual IP that one node can hold", () => {
    draw(
      planOf({
        environments: [
          environmentOf("Alpha", { proxyNodes: 1, vip: true, vipSingleNode: true }),
          environmentOf("Home", { proxyNodes: 3, vip: true, servesTierplan: true, agentNodes: 3 }),
        ],
      }),
    );
    expect(under(PROXIES)).toEqual([
      ["Alpha", "Proxy and virtual IP on 1 node", SINGLE],
      ["Home", "Proxy and virtual IP on 3 nodes", SERVES],
    ]);
    const warning = within(block()).getByText(SINGLE).closest("p") as HTMLElement;
    const icon = warning.querySelector("svg") as SVGElement;
    expect(icon.getAttribute("aria-hidden")).toBe("true");
    expect(icon.getAttribute("class")).toContain("text-status-warning-text");
    // The lines are of the proxies' step only.
    expect(under(AGENTS)).toEqual([["Home", "Agents on 3 nodes"]]);
  });

  it("say that a step with nothing has nothing", () => {
    draw(planOf({ environments: [environmentOf("Alpha", { agentNodes: 1 })] }));
    expect(h4()).toEqual([PROXIES, AGENTS]);
    expect(under(PROXIES)).toEqual([]);
    expect(within(block()).getAllByText(NOTHING_HERE)).toHaveLength(1);
    cleanup();
    draw(planOf({ environments: [environmentOf("Alpha", { proxyNodes: 1 })] }));
    expect(under(AGENTS)).toEqual([]);
    expect(within(block()).getAllByText(NOTHING_HERE)).toHaveLength(1);
  });

  it("say in one sentence that there is nothing at all", () => {
    draw(planOf());
    expect(block().textContent).toBe(`What else gets updated${NOTHING}`);
    expect(h4()).toEqual([]);
  });

  it("show what is skipped and what needs a command under an empty step, not the one sentence", () => {
    draw(planOf({ skipped: [{ environment: "Alpha", reason: "unreachable" }] }));
    expect(h4()).toEqual([PROXIES, AGENTS, "Skipped"]);
    expect(within(block()).getAllByText(NOTHING_HERE)).toHaveLength(2);
    expect(within(block()).queryByText(NOTHING)).toBeNull();
  });
});

describe("a long list", () => {
  const many = (proxies: number, agents: number) =>
    planOf({
      environments: Array.from({ length: Math.max(proxies, agents) }, (_, i) =>
        environmentOf(`env-${i}`, {
          proxyNodes: i < proxies ? 1 : 0,
          agentNodes: i < agents ? 1 : 0,
        }),
      ),
    });

  it("stands open with 6 items", () => {
    draw(many(3, 3));
    expect(trigger("Show what gets updated")).toBeNull();
    expect(under(PROXIES)).toHaveLength(3);
    expect(under(AGENTS)).toHaveLength(3);
  });

  it("is closed behind a button with 7, and says how far each step reaches", () => {
    draw(many(1, 6));
    const button = trigger("Show what gets updated") as HTMLElement;
    expect(button.getAttribute("aria-expanded")).toBe("false");
    expect(button.dataset.variant).toBe("ghost");
    expect(h4()).toEqual([]);
    const text = block().textContent ?? "";
    const first = text.indexOf("Proxies and virtual IPs in 1 environment.");
    const second = text.indexOf("Agents in 6 environments.");
    expect(first).toBeGreaterThan(-1);
    expect(second).toBeGreaterThan(first);
    expect(text.indexOf("Show what gets updated")).toBeGreaterThan(second);
    fireEvent.click(button);
    expect(trigger("Hide what gets updated")?.getAttribute("aria-expanded")).toBe("true");
    expect(under(PROXIES)).toHaveLength(1);
    expect(under(AGENTS)).toHaveLength(6);
  });

  it("has many forms of both counts", () => {
    draw(many(6, 1));
    expect(within(block()).getByText("Proxies and virtual IPs in 6 environments.")).toBeTruthy();
    expect(within(block()).getByText("Agents in 1 environment.")).toBeTruthy();
  });

  it("never closes what is skipped or needs a command", () => {
    draw({
      ...many(4, 4),
      skipped: [{ environment: "Alpha", node: "n1", reason: "offline" }],
      manual: [{ environment: "Bravo", node: "n2", reason: "too_old", command: "docker pull x" }],
    });
    expect(h4()).toEqual(["Skipped", "Needs a command from you"]);
    expect(under("Skipped")).toHaveLength(1);
    expect(under("Needs a command from you")).toHaveLength(1);
  });
});

describe("what is skipped", () => {
  it.each([
    [
      "offline",
      "It was offline. It updates by itself after it's back and this update has finished.",
    ],
    ["unreachable", "TierPlan couldn't reach it."],
    ["auto_off", "Automatic agent updates are off for this environment."],
    ["a_new_reason", "It was skipped."],
  ])("says of %s", (reason, words) => {
    draw(planOf({ skipped: [{ environment: "Alpha", node: "n1", reason }] }));
    expect(under("Skipped")).toEqual([["Alpha, n1", words]]);
  });

  it("names the environment alone where the reason is the whole environment's", () => {
    draw(planOf({ skipped: [{ environment: "Alpha", reason: "auto_off" }] }));
    expect(under("Skipped")[0]?.[0]).toBe("Alpha");
  });
});

describe("what needs a command", () => {
  const COMMAND = "docker pull ghcr.io/ianglennon/tierplan-agent:0.5.1";

  it.each([
    ["version_window", "Its agent is too many versions away for TierPlan to update it."],
    ["too_old", "Its agent is too old to update itself."],
    ["self_update_off", "Self-update is turned off on this host."],
    ["not_allowed", "TierPlan isn't allowed to change it on this host."],
    ["a_new_reason", "TierPlan can't update it. Update it by hand."],
  ])("says of %s", (reason, words) => {
    draw(planOf({ manual: [{ environment: "Alpha", node: "n1", reason }] }));
    expect(under("Needs a command from you")).toEqual([["Alpha, n1", words]]);
  });

  it("says that the command is for after the update, and gives it with its own copy button", () => {
    draw(
      planOf({
        manual: [
          { environment: "Alpha", node: "n1", reason: "too_old", command: COMMAND },
          { environment: "Bravo", node: "", reason: "version_window", command: COMMAND },
        ],
      }),
    );
    const section = within(block()).getByRole("heading", { name: "Needs a command from you" })
      .parentElement as HTMLElement;
    expect(within(section).getByText(MANUAL_INTRO).className).toContain("text-muted-foreground");
    expect(Array.from(section.querySelectorAll("code"), (c) => c.textContent)).toEqual([
      COMMAND,
      COMMAND,
    ]);
    expect(
      within(section).getByRole("button", { name: "Copy the update command for n1 in Alpha" }),
    ).toBeTruthy();
    expect(
      within(section).getByRole("button", {
        name: "Copy the update command for the agents in Bravo",
      }),
    ).toBeTruthy();
  });

  it("shows the reason alone of an entry without a command", () => {
    draw(planOf({ manual: [{ environment: "Alpha", node: "n1", reason: "not_allowed" }] }));
    expect(block().querySelector("code")).toBeNull();
    expect(under("Needs a command from you")).toEqual([
      ["Alpha, n1", "TierPlan isn't allowed to change it on this host."],
    ]);
  });

  it("wraps names and lets a command scroll inside its block", () => {
    const name = "n".repeat(255);
    draw(
      planOf({ manual: [{ environment: name, node: name, reason: "too_old", command: COMMAND }] }),
    );
    const li = block().querySelector("li") as HTMLElement;
    for (const element of [li, li.parentElement as HTMLElement]) {
      expect(element.className.split(" ")).toContain("min-w-0");
    }
    expect(li.querySelector("p")?.className.split(" ")).toContain("wrap-anywhere");
    expect(li.querySelector("pre")?.className.split(" ")).toContain("overflow-x-auto");
  });
});

describe("without the list", () => {
  it("has three skeleton lines and says what is being worked out", () => {
    draw(undefined);
    expect(h3()).toEqual(["What else gets updated"]);
    const busy = block().querySelector('[aria-busy="true"]') as HTMLElement;
    expect(within(busy).getByText(LOADING).className.split(" ")).toEqual(["text-muted-foreground"]);
    expect(busy.querySelectorAll('[data-slot="skeleton"]')).toHaveLength(3);
    expect(within(block()).queryByRole("button")).toBeNull();
  });

  it("says that it failed, with a Check again of its own under it", () => {
    const onAgain = draw(undefined, { failed: true });
    expect(within(block()).getByRole("alert").textContent).toBe(FAILED);
    const again = within(block()).getByRole("button", { name: "Check again" });
    expect(again.dataset.variant).toBe("outline");
    for (const name of ["h-11", "md:h-8"]) expect(again.className.split(" ")).toContain(name);
    fireEvent.click(again);
    expect(onAgain).toHaveBeenCalledTimes(1);
  });

  it("keeps the button in place while it reads again", () => {
    draw(undefined, { failed: true, reading: true });
    const again = within(block()).getByRole("button", { name: "Checking…" });
    expect(again.getAttribute("aria-disabled")).toBe("true");
    expect(again.hasAttribute("disabled")).toBe(false);
  });
});

describe("Check again of a list that failed", () => {
  let paths: string[];
  let planAnswer: () => Response;

  beforeEach(() => {
    paths = [];
    planAnswer = () => Response.json({ status: 500 }, { status: 500 });
    queryClient.setDefaultOptions({ queries: { retry: false, refetchOnWindowFocus: false } });
    vi.stubGlobal(
      "fetch",
      vi.fn(async (req: Request) => {
        const path = new URL(req.url).pathname;
        paths.push(path);
        if (path === "/api/me") return Response.json(makeMe({ instanceAdmin: true }));
        if (path === "/api/settings/self-update") {
          return Response.json({ button: "show", inProgress: null, download: null, last: null });
        }
        if (path === "/api/settings/self-update/rollout/plan") return planAnswer();
        if (path === "/api/settings/update-readiness") {
          return Response.json({
            capability: "yes",
            target: { version: "v0.5.1", skipped: false, image: "", rolledBack: null },
            noTarget: "",
            checks: ["socket", "space", "idle", "verified", "pulled"].map((id) => ({
              id,
              state: "passed",
              reason: "",
              free: 0,
              needed: 0,
              dir: "",
              path: "",
              node: "",
              service: "",
              command: "",
              busy: [],
            })),
            confirmation: "confirm-1",
            shape: "docker_run",
            fileAfter: { state: "none", tag: "" },
          });
        }
        return Response.json({}, { status: 404 });
      }),
    );
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    queryClient.clear();
    resetUpdatingForTests();
  });

  const reads = (end: string) => paths.filter((p) => p === end).length;

  it("comes after one read, although the page's other reads are made twice", async () => {
    queryClient.setDefaultOptions({ queries: { retry: 1, retryDelay: 0 } });
    render(
      <QueryClientProvider client={queryClient}>
        <TooltipProvider>
          <UpdateDialog
            open
            pressed="v0.5.1"
            from="v0.5.0"
            checking={false}
            onClose={() => {}}
            returnFocus={() => {}}
          />
        </TooltipProvider>
      </QueryClientProvider>,
    );
    await screen.findByText(FAILED);
    await act(() => settled(queryClient));
    expect(reads("/api/settings/self-update/rollout/plan")).toBe(1);
  });

  it("reads the list and the readiness again", async () => {
    render(
      <QueryClientProvider client={queryClient}>
        <TooltipProvider>
          <UpdateDialog
            open
            pressed="v0.5.1"
            from="v0.5.0"
            checking={false}
            onClose={() => {}}
            returnFocus={() => {}}
          />
        </TooltipProvider>
      </QueryClientProvider>,
    );
    await screen.findByText(FAILED);
    await act(() => settled(queryClient));
    const plans = reads("/api/settings/self-update/rollout/plan");
    const readiness = reads("/api/settings/update-readiness");
    expect(plans).toBe(1);
    planAnswer = () => Response.json(planOf());
    fireEvent.click(within(block()).getByRole("button", { name: "Check again" }));
    await screen.findByText(NOTHING);
    await act(() => settled(queryClient));
    expect(reads("/api/settings/self-update/rollout/plan")).toBe(plans + 1);
    expect(reads("/api/settings/update-readiness")).toBe(readiness + 1);
  });
});
