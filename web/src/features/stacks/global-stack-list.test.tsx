// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { useState } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { TooltipProvider } from "@/components/ui/tooltip";
import { GlobalStackList } from "@/features/stacks/global-stack-list";
import type { GlobalStackSearch, GlobalStackSearchPatch } from "@/features/stacks/list-search";
import "@/i18n";
import { makeMe } from "@/test-me";
import { splitPermissions } from "@/test-permissions";
import { TestRouter } from "@/test-router";
import { vulnRollup, vulnSummary } from "@/test-vulns";

let me: ReturnType<typeof makeMe>;
let client: QueryClient;
let answer: unknown;
let listStatus: number;
let requests: string[];
// Fields of the answer a test sets on top of the groups.
let extra: Record<string, unknown>;
// The vulnerability summary each environment answers, by environment ID, with its status, a gate that holds
// it back, and the environments it was asked for, in order.
let summaries: Record<string, unknown>;
let summaryStatus: Record<string, number>;
let summaryGates: Record<string, Promise<void>>;
let summaryRequests: string[];

const stack = (over: Record<string, unknown> = {}) => ({
  id: "s1",
  name: "web",
  target: "swarm",
  source: "inline",
  managed: true,
  state: "not_deployed",
  lastDeployedAt: "",
  lastDeployedBy: "",
  hasDraft: false,
  ...over,
});

const group = (
  envId: string,
  envName: string,
  target: string,
  stacks: unknown[],
  over: Record<string, unknown> = {},
) => ({
  envId,
  envName,
  target,
  stacks,
  ...over,
});

// A stack found on the engine that TierPlan did not make.
const unmanaged = (name: string, over: Record<string, unknown> = {}) => ({
  id: "",
  name,
  target: "swarm",
  source: "unmanaged",
  managed: false,
  state: "running",
  lastDeployedAt: "",
  lastDeployedBy: "",
  hasDraft: false,
  servicesRunning: 2,
  servicesTotal: 2,
  unmanaged: { orphan: false, portainer: false, owner: "", adoptable: true, reason: "" },
  ...over,
});

const ENVIRONMENTS = [
  { id: "e1", name: "Prod", envType: "swarm" },
  { id: "e2", name: "Staging", envType: "standalone" },
];

beforeEach(() => {
  me = makeMe({ envs: { e1: "admin", e2: "admin" } });
  answer = {
    groups: [
      group("e1", "Prod", "swarm", [
        stack({ id: "a", name: "alpha" }),
        stack({ id: "b", name: "beta" }),
      ]),
      group("e2", "Staging", "standalone", [
        stack({ id: "c", name: "gamma", target: "standalone" }),
      ]),
    ],
    failedEnvironments: [],
  };
  listStatus = 200;
  requests = [];
  extra = {};
  summaries = {};
  summaryStatus = {};
  summaryGates = {};
  summaryRequests = [];
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  setCsrfToken(null);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const url = new URL(req.url);
      if (url.pathname === "/api/me") return Response.json(me);
      if (url.pathname === "/api/environments") return Response.json({ items: ENVIRONMENTS });
      const summaryPath = /^\/api\/env\/([^/]+)\/vulns\/summary$/.exec(url.pathname);
      if (summaryPath) {
        const envId = summaryPath[1] as string;
        summaryRequests.push(envId);
        const gate = summaryGates[envId];
        if (gate) await gate;
        const status = summaryStatus[envId] ?? 200;
        if (status !== 200) return Response.json({ title: "x", status }, { status });
        return Response.json(summaries[envId] ?? vulnSummary());
      }
      if (url.pathname === "/api/stacks") {
        requests.push(url.search);
        if (listStatus !== 200)
          return Response.json({ title: "x", status: listStatus }, { status: listStatus });
        const groups = (answer as { groups: { stacks: unknown[] }[] }).groups;
        const rows = groups.reduce((n, g) => n + g.stacks.length, 0);
        return Response.json({
          total: rows,
          unfilteredTotal: rows,
          capped: false,
          statusCounts: { degraded: 0, stopped: 0, draft: 0, deployFailed: 0, drifted: 0 },
          ...(answer as object),
          ...extra,
        });
      }
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  client.clear();
});

// The route owns the search; this holds it the way the route's URL does, and reports each change.
function Harness({
  initial,
  onChange,
  creating,
  onCreatingChange,
}: {
  initial: GlobalStackSearch;
  onChange: (patch: GlobalStackSearchPatch) => void;
  creating: boolean;
  onCreatingChange: (open: boolean) => void;
}) {
  const [search, setSearch] = useState(initial);
  return (
    <GlobalStackList
      creating={creating}
      onCreatingChange={onCreatingChange}
      search={search}
      onSearchChange={(patch) => {
        onChange(patch);
        setSearch((prev) => {
          const next: Record<string, unknown> = { ...prev, ...patch };
          for (const key of Object.keys(next)) if (next[key] === undefined) delete next[key];
          return next as GlobalStackSearch;
        });
      }}
    />
  );
}

function mount(initial: GlobalStackSearch = {}, creating = false) {
  const onChange = vi.fn();
  const onCreatingChange = vi.fn();
  render(
    <QueryClientProvider client={client}>
      <TestRouter>
        <TooltipProvider>
          <Harness
            initial={initial}
            onChange={onChange}
            creating={creating}
            onCreatingChange={onCreatingChange}
          />
        </TooltipProvider>
      </TestRouter>
    </QueryClientProvider>,
  );
  return { onChange, onCreatingChange };
}

describe("GlobalStackList", () => {
  it("lists the stacks of every environment under a header band with its name, count and target", async () => {
    mount();
    expect(await screen.findByRole("heading", { name: "Stacks", level: 1 })).toBeTruthy();
    await screen.findByRole("link", { name: "alpha" });
    expect(screen.getByText(/Stacks across your environments\./)).toBeTruthy();
    expect(screen.getByText(/3 stacks in 2 environments$/)).toBeTruthy();
    const bands = document.querySelectorAll('[data-slot="group-header-row"]');
    expect(bands).toHaveLength(2);
    const [prod, staging] = Array.from(bands) as HTMLElement[];
    expect(within(prod as HTMLElement).getByText("Prod")).toBeTruthy();
    expect(within(prod as HTMLElement).getByText("2 stacks")).toBeTruthy();
    expect(within(prod as HTMLElement).getByText("Swarm")).toBeTruthy();
    expect(within(staging as HTMLElement).getByText("Staging")).toBeTruthy();
    expect(within(staging as HTMLElement).getByText("1 stack")).toBeTruthy();
    expect(within(staging as HTMLElement).getByText("Standalone")).toBeTruthy();
  });

  it("names each stack's environment in a column, as a link to that environment's list with its target", async () => {
    mount();
    const row = (await screen.findByRole("link", { name: "gamma" })).closest("tr") as HTMLElement;
    const env = within(row).getByRole("link", { name: "Staging" });
    expect(env.getAttribute("href")).toBe("/env/e2/stacks");
    expect(within(row).getByText("Standalone")).toBeTruthy();
    expect(screen.getByRole("columnheader", { name: "Environment" })).toBeTruthy();
    expect(screen.getByRole("link", { name: "gamma" }).getAttribute("href")).toBe(
      "/env/e2/stacks/c",
    );
  });

  it("shows Services as running over total and a dash for a stack not deployed", async () => {
    answer = {
      groups: [
        group("e1", "Prod", "swarm", [
          stack({
            id: "a",
            name: "alpha",
            state: "degraded",
            servicesRunning: 1,
            servicesTotal: 3,
          }),
          stack({ id: "b", name: "beta" }),
        ]),
      ],
      failedEnvironments: [],
    };
    mount();
    const row = (n: string) => screen.getByRole("link", { name: n }).closest("tr") as HTMLElement;
    await screen.findByRole("link", { name: "alpha" });
    expect(within(row("alpha")).getByText("1/3")).toBeTruthy();
    // Updates and Services both read a dash for a stack that is not deployed and has no roll-up.
    expect(within(row("beta")).getAllByText("—")).toHaveLength(2);
    expect(within(row("beta")).getByText("Never")).toBeTruthy();
  });

  it("puts the environments chosen in the search and asks the server for them", async () => {
    const { onChange } = mount();
    await screen.findByRole("link", { name: "alpha" });
    fireEvent.click(screen.getByRole("button", { name: /Environment/ }));
    fireEvent.click(await screen.findByRole("checkbox", { name: "Staging" }));
    expect(onChange).toHaveBeenCalledWith({ env: "e2" });
    await waitFor(() => expect(requests).toContain("?env=e2"));
    expect(screen.getByRole("button", { name: /1 environment/ })).toBeTruthy();
  });

  it("starts with the environments in the address ticked", async () => {
    mount({ env: "e1,e2" });
    await screen.findByRole("link", { name: "alpha" });
    fireEvent.click(screen.getByRole("button", { name: /Environment/ }));
    expect(
      (await screen.findByRole("checkbox", { name: "Prod" })).getAttribute("aria-checked"),
    ).toBe("true");
    expect(screen.getByRole("checkbox", { name: "Staging" }).getAttribute("aria-checked")).toBe(
      "true",
    );
  });

  it("offers only the environments the user may read stacks on", async () => {
    me = makeMe({ envs: { e1: "viewer", e2: "viewer" } });
    me = {
      ...me,
      permissions: {
        ...me.permissions,
        environments: { e1: ["stacks.read", "environments.read"], e2: ["environments.read"] },
      },
    };
    mount();
    await screen.findByRole("link", { name: "alpha" });
    fireEvent.click(screen.getByRole("button", { name: /Environment/ }));
    expect(await screen.findByRole("checkbox", { name: "Prod" })).toBeTruthy();
    expect(screen.queryByRole("checkbox", { name: "Staging" })).toBeNull();
  });

  it("groups by environment by default and in one list when Group by is None", async () => {
    const { onChange } = mount();
    await screen.findByRole("link", { name: "alpha" });
    const byEnv = screen.getByRole("radio", { name: "Environment" });
    expect(byEnv.getAttribute("aria-checked")).toBe("true");
    fireEvent.click(screen.getByRole("radio", { name: "None" }));
    expect(onChange).toHaveBeenCalledWith({ group: "none" });
    await waitFor(() =>
      expect(document.querySelectorAll('[data-slot="group-header-row"]')).toHaveLength(0),
    );
    expect(screen.getAllByRole("link", { name: /alpha|beta|gamma/ })).toHaveLength(3);
  });

  it("puts a failed environment's notice in place of its group and still renders the others", async () => {
    answer = {
      groups: [group("e1", "Prod", "swarm", [stack({ id: "a", name: "alpha" })])],
      failedEnvironments: [{ envId: "e2", envName: "Staging" }],
    };
    mount();
    await screen.findByRole("link", { name: "alpha" });
    const notice = await screen.findByText("Couldn't load stacks on Staging.");
    expect(notice).toBeTruthy();
    const alert = notice.closest('[role="alert"]') as HTMLElement;
    expect(within(alert).getByRole("button", { name: "Retry" })).toBeTruthy();
    const bands = Array.from(document.querySelectorAll('[data-slot="group-header-row"]'));
    expect(bands.map((b) => b.textContent)).toEqual([
      expect.stringContaining("Prod"),
      expect.stringContaining("Staging"),
    ]);
    const before = requests.length;
    fireEvent.click(within(alert).getByRole("button", { name: "Retry" }));
    await waitFor(() => expect(requests.length).toBeGreaterThan(before));
  });

  it("says no stacks yet when nothing is listed anywhere", async () => {
    answer = { groups: [], failedEnvironments: [] };
    mount();
    expect(await screen.findByRole("heading", { name: "No stacks yet", level: 2 })).toBeTruthy();
    expect(screen.getByText("Stacks you create on any environment show up here.")).toBeTruthy();
  });

  it("shows the failed environments when none could be read at all", async () => {
    answer = { groups: [], failedEnvironments: [{ envId: "e1", envName: "Prod" }] };
    mount();
    expect(await screen.findByText("Couldn't load stacks on Prod.")).toBeTruthy();
  });

  it("says it could not load the stacks, with a retry", async () => {
    listStatus = 500;
    mount();
    expect(await screen.findByText("Couldn't load stacks.")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Retry loading stacks" })).toBeTruthy();
  });

  it("shows eight skeleton rows and the toolbar while the list loads", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (req: Request) => {
        const path = new URL(req.url).pathname;
        if (path === "/api/me") return Response.json(me);
        if (path === "/api/environments") return Response.json({ items: ENVIRONMENTS });
        return new Promise<Response>(() => {});
      }),
    );
    mount();
    const table = await screen.findByRole("table", { name: "Stacks" });
    await waitFor(() => expect(table.getAttribute("aria-busy")).toBe("true"));
    expect(table.querySelectorAll("tbody tr")).toHaveLength(8);
    expect(screen.getByRole("button", { name: /Environment/ })).toBeTruthy();
    expect(screen.getByRole("radio", { name: "None" })).toBeTruthy();
  });

  it("shows the no-permission page to a user who may read stacks nowhere", async () => {
    me = makeMe({
      envs: { e1: "viewer" },
      permissions: splitPermissions(["environments.read"]),
    });
    mount();
    expect(await screen.findByText(/permission/i)).toBeTruthy();
    expect(screen.queryByRole("link", { name: "alpha" })).toBeNull();
  });

  it("renders a stack's name and an environment's name as text", async () => {
    answer = {
      groups: [
        group("e1", "<b>Prod</b>", "swarm", [
          stack({ id: "a", name: "<img src=x onerror=alert(1)>" }),
        ]),
      ],
      failedEnvironments: [],
    };
    mount();
    const link = await screen.findByRole("link", { name: "<img src=x onerror=alert(1)>" });
    expect(link.querySelector("img")).toBeNull();
    expect(document.querySelector("b")).toBeNull();
  });

  it("folds a group away from its header", async () => {
    mount();
    await screen.findByRole("link", { name: "alpha" });
    fireEvent.click(screen.getByRole("button", { name: /Collapse Prod/ }));
    await waitFor(() => expect(screen.queryByRole("link", { name: "alpha" })).toBeNull());
    expect(screen.getByRole("link", { name: "gamma" })).toBeTruthy();
  });
});

const searchOf = (query: string) => new URLSearchParams(query);

describe("GlobalStackList: search, status chips, sort and the cap", () => {
  it("has a search labelled Search stacks and sends it, after 250 ms, to the server", async () => {
    const { onChange } = mount();
    await screen.findByRole("link", { name: "alpha" });
    const box = screen.getByRole("searchbox", { name: "Search stacks" });
    expect(box.getAttribute("placeholder")).toBe("Search by name or service");
    fireEvent.change(box, { target: { value: "gam" } });
    expect(onChange).not.toHaveBeenCalled();
    await waitFor(() => expect(onChange).toHaveBeenCalledWith({ q: "gam" }));
    await waitFor(() => expect(requests.some((r) => searchOf(r).get("q") === "gam")).toBe(true));
  });

  it("sends the search, the statuses, the sort and the environments of the URL", async () => {
    mount({
      q: "a",
      status: "stopped,deploy_failed",
      sort: "lastDeployed",
      dir: "desc",
      env: "e1",
    });
    await screen.findByRole("link", { name: "alpha" });
    await waitFor(() => expect(requests.length).toBeGreaterThan(0));
    const sent = searchOf(requests.at(-1) as string);
    expect(Object.fromEntries(sent)).toEqual({
      q: "a",
      status: "stopped,deploy_failed",
      sort: "lastDeployed",
      dir: "desc",
      env: "e1",
    });
  });

  it("shows the status chips with the counts of the whole set, and puts a chosen one in the URL", async () => {
    extra = { statusCounts: { degraded: 4, stopped: 0, draft: 1, deployFailed: 2, drifted: 3 } };
    const { onChange } = mount({ q: "zzz" });
    await screen.findByRole("link", { name: "alpha" });
    const group = screen.getByRole("group", { name: "Filter by status" });
    expect(group.className).toContain("flex-wrap");
    for (const label of ["Degraded 4", "Stopped 0", "Draft 1", "Deploy failed 2", "Drifted 3"]) {
      expect(within(group).getByRole("button", { name: label })).toBeTruthy();
    }
    fireEvent.click(within(group).getByRole("button", { name: "Deploy failed 2" }));
    expect(onChange).toHaveBeenLastCalledWith({ status: "deploy_failed" });
  });

  it("offers Clear filters while a search, a chip or an environment is on, and clears them all", async () => {
    const { onChange } = mount({ q: "a", status: "draft", env: "e1" });
    await screen.findByRole("link", { name: "alpha" });
    fireEvent.click(screen.getByRole("button", { name: "Clear filters" }));
    expect(onChange).toHaveBeenCalledWith({ q: undefined, status: undefined, env: undefined });
    await waitFor(() => expect(screen.queryByRole("button", { name: "Clear filters" })).toBeNull());
  });

  it("does not offer Clear filters when only the grouping or the sort is set", async () => {
    mount({ group: "none", sort: "state" });
    await screen.findByRole("link", { name: "alpha" });
    expect(screen.queryByRole("button", { name: "Clear filters" })).toBeNull();
  });

  it("says nothing matches the search, or the filters, when stacks exist but none are listed", async () => {
    answer = { groups: [], failedEnvironments: [] };
    extra = { unfilteredTotal: 7 };
    const { onChange } = mount({ q: "zzz" });
    expect(
      await screen.findByRole("heading", { name: "No stacks match “zzz”.", level: 2 }),
    ).toBeTruthy();
    // The search box has a Clear search of its own, above the empty state's.
    const clears = screen.getAllByRole("button", { name: "Clear search" });
    fireEvent.click(clears[clears.length - 1] as HTMLElement);
    expect(onChange).toHaveBeenCalledWith({ q: undefined });
    cleanup();
    client.clear();
    mount({ status: "draft" });
    expect(
      await screen.findByRole("heading", { name: "No stacks match these filters.", level: 2 }),
    ).toBeTruthy();
  });

  it("counts n of total while a filter is on, and the plain count otherwise", async () => {
    extra = { total: 3, unfilteredTotal: 9 };
    mount({ status: "draft" });
    await screen.findByRole("link", { name: "alpha" });
    expect(screen.getByText(/3 of 9 stacks in 2 environments$/)).toBeTruthy();
  });

  it("says Showing the first 500 of n when the server capped the list", async () => {
    extra = { capped: true, total: 640, unfilteredTotal: 640 };
    mount();
    await screen.findByRole("link", { name: "alpha" });
    expect(
      screen.getByText("Showing the first 500 of 640. Narrow the search to see the rest."),
    ).toBeTruthy();
  });

  it("sorts by Name, State and Last deployed from the headers, with aria-sort", async () => {
    const { onChange } = mount();
    await screen.findByRole("link", { name: "alpha" });
    const header = (n: string) => screen.getByRole("columnheader", { name: n });
    expect(header("Name").getAttribute("aria-sort")).toBe("ascending");
    expect(header("State").getAttribute("aria-sort")).toBe("none");
    expect(header("Environment").getAttribute("aria-sort")).toBeNull();
    fireEvent.click(within(header("State")).getByRole("button"));
    expect(onChange).toHaveBeenLastCalledWith({ sort: "state", dir: "asc" });
    fireEvent.click(within(header("State")).getByRole("button"));
    expect(onChange).toHaveBeenLastCalledWith({ sort: "state", dir: "desc" });
    await waitFor(() => expect(header("State").getAttribute("aria-sort")).toBe("descending"));
    fireEvent.click(within(header("Last deployed")).getByRole("button"));
    expect(onChange).toHaveBeenLastCalledWith({ sort: "lastDeployed", dir: "asc" });
  });

  it("keeps the server's order inside each environment", async () => {
    answer = {
      groups: [
        group("e1", "Prod", "swarm", [
          stack({ id: "z", name: "zulu" }),
          stack({ id: "a", name: "alpha" }),
        ]),
      ],
      failedEnvironments: [],
    };
    mount({ sort: "state", dir: "desc" });
    await screen.findByRole("link", { name: "zulu" });
    const rows = screen.getAllByRole("row").slice(2);
    expect(rows.map((r) => within(r).getAllByRole("link")[0]?.textContent)).toEqual([
      "zulu",
      "alpha",
    ]);
  });

  it("sorts one list across the environments when Group by is None", async () => {
    answer = {
      groups: [
        group("e1", "Prod", "swarm", [
          stack({ id: "b", name: "beta" }),
          stack({ id: "d", name: "delta" }),
        ]),
        group("e2", "Staging", "standalone", [
          stack({ id: "a", name: "alpha", target: "standalone" }),
          stack({ id: "g", name: "gamma", target: "standalone" }),
        ]),
      ],
      failedEnvironments: [],
    };
    mount({ group: "none" });
    await screen.findByRole("link", { name: "alpha" });
    const order = () =>
      screen
        .getAllByRole("row")
        .slice(1)
        .map((r) => within(r).getAllByRole("link")[0]?.textContent);
    expect(order()).toEqual(["alpha", "beta", "delta", "gamma"]);
    fireEvent.click(within(screen.getByRole("columnheader", { name: "Name" })).getByRole("button"));
    await waitFor(() => expect(order()).toEqual(["gamma", "delta", "beta", "alpha"]));
  });

  it("labels a stack with an operation under way and turns its menu off", async () => {
    answer = {
      groups: [
        group("e1", "Prod", "swarm", [
          stack({ id: "a", name: "alpha", state: "deploying" }),
          stack({ id: "b", name: "beta", state: "running", servicesRunning: 2, servicesTotal: 2 }),
        ]),
      ],
      failedEnvironments: [],
    };
    mount();
    await screen.findByRole("link", { name: "beta" });
    const row = (n: string) => screen.getByRole("link", { name: n }).closest("tr") as HTMLElement;
    expect(within(row("alpha")).getByText("Deploying…")).toBeTruthy();
    expect(
      (within(row("alpha")).getByRole("button", { name: "Actions for alpha" }) as HTMLButtonElement)
        .disabled,
    ).toBe(true);
    expect(
      (within(row("beta")).getByRole("button", { name: "Actions for beta" }) as HTMLButtonElement)
        .disabled,
    ).toBe(false);
  });
});

describe("GlobalStackList: Create stack", () => {
  it("offers Create stack to a user who may create stacks on at least one environment", async () => {
    const { onCreatingChange } = mount();
    await screen.findByRole("link", { name: "alpha" });
    fireEvent.click(screen.getByRole("button", { name: "Create stack" }));
    expect(onCreatingChange).toHaveBeenCalledWith(true);
  });

  it("hides Create stack from a user who may create stacks nowhere", async () => {
    me = makeMe({ envs: { e1: "operator", e2: "viewer" } });
    mount();
    await screen.findByRole("link", { name: "alpha" });
    expect(screen.queryByRole("button", { name: "Create stack" })).toBeNull();
  });

  it("offers Create stack in the empty state when there is no stack anywhere", async () => {
    answer = { groups: [], failedEnvironments: [] };
    const { onCreatingChange } = mount();
    await screen.findByRole("heading", { name: "No stacks yet", level: 2 });
    const buttons = screen.getAllByRole("button", { name: "Create stack" });
    expect(buttons).toHaveLength(2);
    fireEvent.click(buttons[buttons.length - 1] as HTMLElement);
    expect(onCreatingChange).toHaveBeenCalledWith(true);
  });

  it("shows the dialog, which asks for the environment, while the address says new=1", async () => {
    mount({}, true);
    const dialog = await screen.findByRole("dialog", { name: "Create a stack" });
    expect(await within(dialog).findByRole("combobox", { name: "Environment" })).toBeTruthy();
  });
});

describe("GlobalStackList: Managed and Unmanaged", () => {
  const withUnmanaged = () => {
    answer = {
      groups: [
        group("e1", "Prod", "swarm", [stack({ id: "a", name: "alpha" }), unmanaged("legacy")], {
          kindCounts: { all: 2, managed: 1, unmanaged: 1 },
        }),
        group("e2", "Staging", "standalone", [stack({ id: "c", name: "gamma" })], {
          kindCounts: { all: 1, managed: 1, unmanaged: 0 },
        }),
      ],
      failedEnvironments: [],
    };
    extra = { kindCounts: { all: 3, managed: 2, unmanaged: 1 } };
  };

  it("lists unmanaged stacks with the badge beside the managed ones, and counts them in the caption", async () => {
    withUnmanaged();
    mount();
    const row = (await screen.findByText("legacy")).closest("tr") as HTMLElement;
    expect(within(row).getByText("Unmanaged")).toBeTruthy();
    expect(screen.getByText(/Stacks across your environments\./)).toBeTruthy();
    expect(screen.getByText(/3 stacks in 2 environments, 1 unmanaged$/)).toBeTruthy();
  });

  it("shows the Show group with the counts of the whole set and puts the kind in the URL", async () => {
    withUnmanaged();
    const { onChange } = mount();
    await screen.findByText("legacy");
    const show = screen.getByRole("group", { name: "Show" });
    expect(within(show).getByRole("radio", { name: "All, 3" })).toBeTruthy();
    expect(within(show).getByRole("radio", { name: "Managed, 2" })).toBeTruthy();
    fireEvent.click(within(show).getByRole("radio", { name: "Unmanaged, 1" }));
    expect(onChange).toHaveBeenLastCalledWith({ kind: "unmanaged" });
  });

  it("restores the kind from the URL, sends it, and clears it with the other filters", async () => {
    withUnmanaged();
    const { onChange } = mount({ kind: "unmanaged" });
    await screen.findByText("legacy");
    await waitFor(() => expect(requests.at(-1)).toContain("kind=unmanaged"));
    expect(screen.getByRole("radio", { name: "Unmanaged, 1" }).getAttribute("aria-checked")).toBe(
      "true",
    );
    fireEvent.click(screen.getByRole("button", { name: "Clear filters" }));
    expect(onChange).toHaveBeenCalledWith({
      q: undefined,
      status: undefined,
      env: undefined,
      kind: undefined,
    });
  });

  it("shows the retry row inside the group of the environment whose discovery failed", async () => {
    answer = {
      groups: [
        group("e1", "Prod", "swarm", [stack({ id: "a", name: "alpha" })], {
          discoveryFailed: true,
          kindCounts: { all: 1, managed: 1, unmanaged: 0 },
        }),
      ],
      failedEnvironments: [],
    };
    mount();
    await screen.findByRole("link", { name: "alpha" });
    expect(screen.getByText("Couldn't look for unmanaged stacks on Prod.")).toBeTruthy();
    const before = requests.length;
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    await waitFor(() => expect(requests.length).toBeGreaterThan(before));
  });

  it("shows the retry row for an environment with no stacks whose discovery failed", async () => {
    answer = {
      groups: [
        group("e1", "Prod", "swarm", [], {
          discoveryFailed: true,
          kindCounts: { all: 0, managed: 0, unmanaged: 0 },
        }),
      ],
      failedEnvironments: [],
    };
    mount();
    expect(await screen.findByText("Couldn't look for unmanaged stacks on Prod.")).toBeTruthy();
  });

  it("says there are no unmanaged stacks, and no managed ones, with a way to clear the filter", async () => {
    answer = { groups: [], failedEnvironments: [] };
    extra = { unfilteredTotal: 2, kindCounts: { all: 2, managed: 2, unmanaged: 0 } };
    mount({ kind: "unmanaged" });
    expect(
      await screen.findByRole("heading", { name: "No unmanaged stacks", level: 2 }),
    ).toBeTruthy();
    expect(screen.getAllByRole("button", { name: "Clear filters" }).length).toBeGreaterThan(0);
    cleanup();

    extra = { unfilteredTotal: 2, kindCounts: { all: 2, managed: 0, unmanaged: 2 } };
    mount({ kind: "managed" });
    expect(
      await screen.findByRole("heading", { name: "No managed stacks", level: 2 }),
    ).toBeTruthy();
  });
});

describe("GlobalStackList: the Updates available filter (12-10)", () => {
  it("puts updates=available in the search and asks the server for it", async () => {
    const { onChange } = mount();
    await screen.findByRole("link", { name: "alpha" });
    fireEvent.click(screen.getByRole("button", { name: "Updates available" }));
    expect(onChange).toHaveBeenLastCalledWith({ updates: "available" });
    await waitFor(() =>
      expect(requests.some((r) => searchOf(r).get("updates") === "available")).toBe(true),
    );
  });

  it("counts as a filter: Clear filters shows and resets it", async () => {
    const { onChange } = mount({ updates: "available" });
    await screen.findByRole("link", { name: "alpha" });
    expect(
      screen.getByRole("button", { name: "Updates available" }).getAttribute("aria-pressed"),
    ).toBe("true");
    fireEvent.click(screen.getByRole("button", { name: "Clear filters" }));
    expect(onChange).toHaveBeenLastCalledWith(expect.objectContaining({ updates: undefined }));
  });

  it("names an environment whose checks could not be read, not as one with no update available", async () => {
    answer = { groups: [], failedEnvironments: [{ envId: "e1", envName: "Prod" }] };
    mount({ updates: "available" });
    const notice = await screen.findByText("Couldn't load stacks on Prod.");
    expect(
      within(notice.closest('[role="alert"]') as HTMLElement).getByRole("button"),
    ).toBeTruthy();
    // The list does not say there are no stacks while an environment that may hold some is named.
    expect(screen.queryByRole("heading", { name: "No stacks yet", level: 2 })).toBeNull();
  });
});

describe("GlobalStackList: the Vulnerabilities column (34-11)", () => {
  const SIX = {
    groups: [
      group("e1", "Prod", "swarm", [
        stack({ id: "a", name: "alpha" }),
        stack({ id: "b", name: "beta" }),
        stack({ id: "c", name: "gamma" }),
      ]),
      group("e2", "Staging", "standalone", [
        stack({ id: "d", name: "delta", target: "standalone" }),
        stack({ id: "e", name: "epsilon", target: "standalone" }),
        stack({ id: "f", name: "zeta", target: "standalone" }),
      ]),
    ],
    failedEnvironments: [],
  };
  const cellOf = (name: string) => {
    const row = screen.getByRole("link", { name }).closest("tr");
    if (!row) throw new Error(`no row for ${name}`);
    return row;
  };

  it("asks for one summary per visible environment, however many stacks it has", async () => {
    answer = SIX;
    mount();
    await screen.findByRole("link", { name: "alpha" });
    await waitFor(() => expect(screen.queryAllByTestId("vuln-badge-loading")).toHaveLength(0));
    expect([...summaryRequests].sort()).toEqual(["e1", "e2"]);
  });

  it("shows each row the state of its own environment's summary", async () => {
    answer = SIX;
    summaries = {
      e1: vulnSummary({ stacks: [vulnRollup({ name: "alpha", state: "clean" })] }),
      e2: vulnSummary({
        stacks: [vulnRollup({ name: "delta", state: "agent_needed", reason: "local_socket_only" })],
      }),
    };
    mount();
    await screen.findByRole("link", { name: "alpha" });
    await waitFor(() => expect(within(cellOf("alpha")).getByText("None found")).toBeTruthy());
    expect(within(cellOf("delta")).getByText("Agent needed")).toBeTruthy();
    // A name one environment lists is not read from another's summary. beta was never deployed, so it has no
    // container on the engine and no image to rate (D-27).
    expect(within(cellOf("beta")).getByText("No running images")).toBeTruthy();
  });

  it("keeps Prod's badges while Staging's summary is pending, and shows Staging's rows the Skeleton", async () => {
    answer = SIX;
    summaries = { e1: vulnSummary({ stacks: [vulnRollup({ name: "alpha", state: "clean" })] }) };
    let release = () => {};
    summaryGates = {
      e2: new Promise<void>((resolve) => {
        release = resolve;
      }),
    };
    mount();
    await screen.findByRole("link", { name: "alpha" });
    await waitFor(() => expect(within(cellOf("alpha")).getByText("None found")).toBeTruthy());
    for (const name of ["delta", "epsilon", "zeta"]) {
      expect(within(cellOf(name)).getByTestId("vuln-badge-loading")).toBeTruthy();
      expect(within(cellOf(name)).queryByText("None found")).toBeNull();
    }
    expect(within(cellOf("beta")).queryByTestId("vuln-badge-loading")).toBeNull();
    release();
    await waitFor(() => expect(screen.queryAllByTestId("vuln-badge-loading")).toHaveLength(0));
  });

  it("reads Unavailable for Staging when its summary fails, and leaves Prod's rows alone", async () => {
    answer = SIX;
    summaries = { e1: vulnSummary({ stacks: [vulnRollup({ name: "alpha", state: "clean" })] }) };
    summaryStatus = { e2: 500 };
    mount();
    await screen.findByRole("link", { name: "alpha" });
    await waitFor(() => expect(within(cellOf("delta")).getByText("Unavailable")).toBeTruthy());
    for (const name of ["delta", "epsilon", "zeta"]) {
      expect(within(cellOf(name)).queryByText("None found")).toBeNull();
    }
    expect(within(cellOf("alpha")).getByText("None found")).toBeTruthy();
    expect(within(cellOf("beta")).queryByText("Unavailable")).toBeNull();
  });
});
