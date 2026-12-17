// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { toast } from "sonner";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import type { TeamDetail } from "@/api/teams";
import { Toaster } from "@/components/ui/sonner";
import { AddMembersPopover } from "@/features/access/add-members-popover";
import "@/i18n";

// The Add members popover lists users and service accounts together (AM-04, D-05, D-15). The
// badge comes from the API flag only: the human is named "ci-bot-human" next to a service account
// named "ci-bot".

function userBody(id: string, username: string, over: Record<string, unknown> = {}) {
  return {
    id,
    username,
    displayName: "",
    email: "",
    instanceAdmin: false,
    status: "active",
    teams: [],
    teamCount: 0,
    lastInstanceAdmin: false,
    createdAt: "2026-10-01T10:00:00Z",
    updatedAt: "2026-10-07T10:00:00Z",
    ...over,
  };
}

function saBody(id: string, name: string, description = "") {
  return {
    id,
    name,
    description,
    status: "active",
    liveTokens: 0,
    teamCount: 0,
    createdBy: "admin",
    createdByDeleted: false,
    createdAt: "2026-10-01T10:00:00Z",
  };
}

const TEAM = {
  id: "t1",
  name: "ops",
  memberCount: 0,
  grantCount: 0,
  createdAt: "2026-10-01T10:00:00Z",
  updatedAt: "2026-10-07T10:00:00Z",
  members: [],
} as unknown as TeamDetail;

let users: unknown[];
let serviceAccounts: () => Response | Promise<Response>;
let seen: string[];
let sent: Record<string, unknown>;

beforeEach(() => {
  queryClient.setDefaultOptions({ queries: { retry: false, refetchOnWindowFocus: false } });
  setCsrfToken("csrf");
  seen = [];
  sent = {};
  users = [userBody("u1", "zed"), userBody("u2", "bob"), userBody("u3", "ci-bot-human")];
  serviceAccounts = () =>
    Response.json({ items: [saBody("s1", "ci-bot", "deploys"), saBody("s2", "alpha-sa")] });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      seen.push(`${req.method} ${path}`);
      if (path === "/api/users") return Response.json(users);
      if (path === "/api/service-accounts") return serviceAccounts();
      if (path === "/api/teams/t1/members" && req.method === "POST") {
        sent = await req.clone().json();
        return Response.json({ added: (sent.userIds as string[]).length });
      }
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  toast.dismiss();
  cleanup();
  vi.unstubAllGlobals();
  queryClient.clear();
  setCsrfToken(null);
});

function renderPopover(team: TeamDetail = TEAM) {
  return render(
    <QueryClientProvider client={queryClient}>
      <AddMembersPopover team={team} />
      <Toaster />
    </QueryClientProvider>,
  );
}

async function openList() {
  fireEvent.click(screen.getByRole("button", { name: "Add members" }));
  return screen.findByRole("listbox", { name: "Users" });
}

const names = (list: HTMLElement) =>
  within(list)
    .getAllByRole("option")
    .map((o) => o.querySelector("[title]")?.getAttribute("title"));

describe("the merged list", () => {
  it("sorts users and service accounts together by name, with the badge and description on service accounts only", async () => {
    renderPopover();
    const list = await openList();
    await within(list).findByText("alpha-sa");
    expect(names(list)).toEqual(["alpha-sa", "bob", "ci-bot", "ci-bot-human", "zed"]);

    const sa = within(list).getByRole("option", { name: /^ci-botdeploys/ });
    expect(within(sa).getByText("Service account")).toBeTruthy();
    expect(within(sa).getByText("deploys")).toBeTruthy();
    const human = within(list).getByRole("option", { name: /ci-bot-human/ });
    expect(within(human).queryByText("Service account")).toBeNull();
    expect(within(list).getAllByText("Service account")).toHaveLength(2);
  });

  it("does not offer a current member, human or service account", async () => {
    const team = {
      ...TEAM,
      members: [
        { userId: "u2", username: "bob", service: false },
        { userId: "s1", username: "ci-bot", service: true },
      ],
    } as unknown as TeamDetail;
    renderPopover(team);
    const list = await openList();
    await within(list).findByText("alpha-sa");
    expect(names(list)).toEqual(["alpha-sa", "ci-bot-human", "zed"]);
  });

  it("finds a service account by its description", async () => {
    renderPopover();
    const list = await openList();
    await within(list).findByText("alpha-sa");
    fireEvent.change(screen.getByPlaceholderText(/Search/), { target: { value: "deploys" } });
    expect(names(list)).toEqual(["ci-bot"]);
  });
});

describe("the service-account read", () => {
  it("lists and adds the users while it is pending, then adds the service accounts when they arrive", async () => {
    let release: () => void = () => {};
    serviceAccounts = () =>
      new Promise<Response>((resolve) => {
        release = () => resolve(Response.json({ items: [saBody("s2", "alpha-sa")] }));
      });
    renderPopover();
    const list = await openList();
    await within(list).findByText("bob");
    expect(names(list)).toEqual(["bob", "ci-bot-human", "zed"]);
    fireEvent.click(within(list).getByText("bob"));
    expect(await screen.findByRole("button", { name: "Add 1 member" })).toBeTruthy();
    release();
    await within(list).findByText("alpha-sa");
    expect(names(list)).toEqual(["alpha-sa", "bob", "ci-bot-human", "zed"]);
    // What was picked is kept.
    expect(screen.getByRole("button", { name: "Add 1 member" })).toBeTruthy();
  });

  it("keeps the users working and shows no error when the read fails", async () => {
    serviceAccounts = () => Response.json({}, { status: 500 });
    renderPopover();
    const list = await openList();
    await within(list).findByText("bob");
    await waitFor(() => expect(seen).toContain("GET /api/service-accounts"));
    expect(names(list)).toEqual(["bob", "ci-bot-human", "zed"]);
    expect(screen.queryByRole("alert")).toBeNull();
    expect(screen.queryByText("Service account")).toBeNull();
  });
});

describe("adding", () => {
  it("sends both IDs in one request and reads the service accounts again", async () => {
    renderPopover();
    const list = await openList();
    await within(list).findByText("alpha-sa");
    fireEvent.click(within(list).getByText("deploys"));
    fireEvent.click(within(list).getByText("bob"));
    fireEvent.click(await screen.findByRole("button", { name: "Add 2 members" }));
    expect(await screen.findByText("2 members added to ops.")).toBeTruthy();
    expect(sent).toEqual({ userIds: ["s1", "u2"] });
    await waitFor(() =>
      expect(seen.filter((s) => s === "GET /api/service-accounts").length).toBeGreaterThan(1),
    );
  });
});
