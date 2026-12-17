// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRouter, RouterProvider } from "@tanstack/react-router";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import {
  createServiceAccount,
  deleteServiceAccount,
  disableServiceAccount,
  enableServiceAccount,
  updateServiceAccount,
} from "@/api/service-accounts";
import { FakeEventSource } from "@/features/dashboard/fake-event-source";
import { routeTree } from "@/routeTree.gen";
import "@/i18n";
import { makeMe } from "@/test-me";

function accountBody(over: Record<string, unknown> = {}) {
  return {
    id: "sa1",
    name: "ci-deploy",
    description: "Nightly deploys from CI",
    status: "active",
    teamCount: 0,
    liveTokens: 0,
    createdBy: "ada",
    createdByDeleted: false,
    createdAt: "2026-10-01T10:00:00Z",
    updatedAt: "2026-10-07T10:00:00.123456789Z",
    teams: [],
    ...over,
  };
}

let current: Record<string, unknown>;
let account: Record<string, unknown>;
// What GET /api/service-accounts/sa1 answers.
let getAccount: () => Response | Promise<Response>;
let seen: string[];
// What the write routes answer, and the JSON each was sent, by "METHOD path".
let write: (req: Request) => Response | Promise<Response>;
let sent: Record<string, unknown>;
// What GET /api/users/sa1/access answers (grants are keyed on the account's ID), and what the
// teams and environments lists hold.
let access: Record<string, unknown>;
let scrolled: HTMLElement[];
// The teams on /api/teams.
let allTeams: Array<Record<string, unknown>>;

const defaultQueryOptions = queryClient.getDefaultOptions();

beforeEach(() => {
  // The app retries a failed read once after a second; a test of an error state should not wait.
  queryClient.setDefaultOptions({ queries: { retry: false, refetchOnWindowFocus: false } });
  current = makeMe({ instanceAdmin: true, id: "me" });
  account = accountBody();
  getAccount = () => Response.json(account);
  seen = [];
  sent = {};
  write = () => Response.json(account);
  access = { instanceAdmin: false, environments: [], grants: [] };
  scrolled = [];
  allTeams = [
    { id: "t1", name: "ops", memberCount: 0, grantCount: 0 },
    { id: "t2", name: "dev", memberCount: 0, grantCount: 0 },
  ];
  Element.prototype.scrollIntoView = function (this: HTMLElement) {
    scrolled.push(this);
  };
  setCsrfToken("csrf");
  FakeEventSource.reset();
  vi.stubGlobal("EventSource", FakeEventSource);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      seen.push(`${req.method} ${path}`);
      if (path === "/api/instance") {
        return Response.json({ instanceName: "Lab", needsSetup: false, rememberDays: 30 });
      }
      if (path === "/api/me") return Response.json(current);
      if (path === "/api/version") {
        return Response.json({
          commit: "",
          display: "v0.1.0",
          sourceTreeUrl: "https://example.test/tree",
          sourceUrl: "https://example.test",
          version: "v0.1.0",
        });
      }
      if (path === "/api/service-accounts" && req.method === "GET") {
        return Response.json({ items: [account] });
      }
      if (path === "/api/service-accounts/sa1" && req.method === "GET") return getAccount();
      if (path === "/api/teams" && req.method === "GET") return Response.json(allTeams);
      if (path === "/api/teams/t1/members" && req.method === "POST") {
        sent[`${req.method} ${path}`] = await req.clone().json();
        account = accountBody({ teams: [{ id: "t1", name: "ops" }], teamCount: 1 });
        return Response.json({ added: 1 });
      }
      if (path === "/api/users/sa1/access") return Response.json(access);
      if (path === "/api/environments") {
        const env = { id: "env-a", name: "Alpha", kind: "agent", enabled: true };
        return Response.json({ items: [{ ...env, status: { state: "online" } }], total: 1 });
      }
      if (path === "/api/users/sa1/grants" && req.method === "PUT") {
        const body = (await req.clone().json()) as Record<string, unknown>;
        sent[`${req.method} ${path}`] = body;
        access = {
          instanceAdmin: false,
          environments: [
            {
              envId: "env-a",
              envName: "Alpha",
              role: body.role,
              extras: [],
              sources: [{ kind: "direct" }],
              inherited: false,
            },
          ],
          grants: [],
        };
        return Response.json(
          {
            id: "g1",
            subjectType: "user",
            subjectId: "sa1",
            scope: "env",
            envId: "env-a",
            envName: "Alpha",
            role: body.role,
            extras: [],
            createdAt: "2026-10-08T10:00:00Z",
          },
          { status: 201 },
        );
      }
      if (path.startsWith("/api/service-accounts") && req.method !== "GET") {
        sent[`${req.method} ${path}`] = await req
          .clone()
          .json()
          .catch(() => undefined);
        return write(req);
      }
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  queryClient.setDefaultOptions(defaultQueryOptions);
  cleanup();
  vi.unstubAllGlobals();
  queryClient.clear();
  setCsrfToken(null);
  document.title = "";
});

function renderAt(path: string) {
  const router = createRouter({
    routeTree,
    history: createMemoryHistory({ initialEntries: [path] }),
  });
  render(
    <QueryClientProvider client={queryClient}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
  return router;
}

const PAGE = "/settings/access/service-accounts/sa1";

// The value of the Created row of the Details card.
function createdValue(details: HTMLElement): HTMLElement {
  return within(details).getByText("Created").nextElementSibling as HTMLElement;
}

describe("the service account page", () => {
  it("shows the breadcrumb, the name as the title, the badge, the status and the created line", async () => {
    renderAt(PAGE);
    const nav = await screen.findByRole("navigation", { name: "Breadcrumb" });
    expect(
      within(nav)
        .getAllByRole("listitem")
        .map((li) => li.textContent),
    ).toEqual(["Settings", "Access", "Service accounts", "ci-deploy"]);
    expect(within(nav).getByRole("link", { name: "Service accounts" }).getAttribute("href")).toBe(
      "/settings/access/service-accounts",
    );
    expect(screen.getByRole("heading", { level: 2, name: "ci-deploy" })).toBeTruthy();
    const header = screen.getByRole("heading", { level: 2, name: "ci-deploy" }).parentElement;
    expect(within(header as HTMLElement).getByText("Service account")).toBeTruthy();
    expect(within(header as HTMLElement).getByText("Active")).toBeTruthy();
    expect(document.title).toBe("ci-deploy · Lab");

    const details = screen.getByRole("region", { name: "Details" });
    expect(within(details).getByText("It can't be changed.")).toBeTruthy();
    expect(
      within(details).getByText(
        "Not possible. It has no password, and it never gets an invite or reset link.",
      ),
    ).toBeTruthy();
    // "{when} by {username}", the time as a <time> element.
    const created = createdValue(details);
    expect(created.textContent).toMatch(/ by ada$/);
    expect(created.querySelector("time")?.getAttribute("datetime")).toBe("2026-10-01T10:00:00Z");
  });

  it("marks a deleted creator and leaves the creator out when none is on record", async () => {
    account = accountBody({ createdByDeleted: true });
    renderAt(PAGE);
    const details = await screen.findByRole("region", { name: "Details" });
    expect(createdValue(details).textContent).toMatch(/ by ada \(deleted\)$/);

    cleanup();
    queryClient.clear();
    account = accountBody({ createdBy: "", createdByDeleted: false });
    renderAt(PAGE);
    const again = await screen.findByRole("region", { name: "Details" });
    expect(createdValue(again).textContent).not.toMatch(/ by /);
    expect(createdValue(again).querySelector("time")).not.toBeNull();
  });

  it("shows Disabled for a disabled account", async () => {
    account = accountBody({ status: "disabled" });
    renderAt(PAGE);
    expect(await screen.findByText("Disabled")).toBeTruthy();
  });

  it("wraps a 32-character name in the title and the breadcrumb", async () => {
    const name = "a".repeat(32);
    account = accountBody({ name });
    renderAt(PAGE);
    const heading = await screen.findByRole("heading", { level: 2, name });
    expect(heading.className).toContain("break-words");
    const nav = screen.getByRole("navigation", { name: "Breadcrumb" });
    expect(within(nav).getByText(name).className).toContain("break-words");
  });

  it("shows a skeleton in the final layout while the account loads", async () => {
    getAccount = () => new Promise<Response>(() => undefined);
    renderAt(PAGE);
    const busy = await screen.findByText("Loading service account");
    expect((busy.parentElement as HTMLElement).getAttribute("aria-busy")).toBe("true");
  });

  it("shows the error with Retry when the load fails, and loads on Retry", async () => {
    getAccount = () => Response.json({ status: 500, title: "x", detail: "x" }, { status: 500 });
    renderAt(PAGE);
    expect(await screen.findByText("Couldn't load this service account.")).toBeTruthy();
    getAccount = () => Response.json(account);
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(await screen.findByRole("heading", { level: 2, name: "ci-deploy" })).toBeTruthy();
  });

  it("shows the Page not found page for an unknown id or a person's id", async () => {
    getAccount = () =>
      Response.json(
        { status: 404, type: "service_account_not_found", title: "Not Found", detail: "x" },
        { status: 404 },
      );
    renderAt(PAGE);
    expect(await screen.findByText("Page not found")).toBeTruthy();
    expect(seen.filter((s) => s === "GET /api/service-accounts/sa1")).toHaveLength(1); // a 404 is not retried
  });

  it("is refused for someone who does not hold users.manage", async () => {
    current = makeMe({ envs: { e1: "admin" } });
    renderAt(PAGE);
    await waitFor(() => expect(screen.queryByRole("heading", { name: "ci-deploy" })).toBeNull());
    expect(seen).not.toContain("GET /api/service-accounts/sa1");
  });

  it("offers no password, invite, reset, unlock, profile, session, instance-admin or owned control", async () => {
    renderAt(PAGE);
    await screen.findByRole("heading", { level: 2, name: "ci-deploy" });
    const forbidden =
      /password|invite|reset|unlock|profile|session|instance admin|instance administrator|owned/i;
    // A control is a button, link, checkbox, switch or text field by name; the Sign-in sentence is
    // text, not a control.
    for (const role of ["button", "link", "checkbox", "switch", "textbox", "menuitem"] as const) {
      for (const el of screen.queryAllByRole(role)) {
        const name = el.getAttribute("aria-label") ?? el.textContent ?? "";
        expect(name, `${role} "${name}"`).not.toMatch(forbidden);
      }
    }
    expect(
      screen.queryByRole("region", { name: /profile|sessions|owned|instance admin/i }),
    ).toBeNull();
  });
});

describe("the Access card of a service account", () => {
  it("shows the Access card after Details and grants Operator on an environment against the account's ID", async () => {
    renderAt(PAGE);
    const heading = await screen.findByRole("heading", { level: 3, name: "Access" });
    const card = heading.closest("section") as HTMLElement;
    expect(card.id).toBe("access");
    const details = screen.getByRole("region", { name: "Details" });
    expect(details.compareDocumentPosition(card) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(
      await within(card).findByText("ci-deploy has no access to any environment."),
    ).toBeTruthy();

    fireEvent.click(within(card).getByRole("button", { name: "Add access" }));
    const dialog = await screen.findByRole("dialog", { name: "Add access" });
    const trigger = await within(dialog).findByRole("combobox", { name: "Environment" });
    await waitFor(() => expect((trigger as HTMLButtonElement).disabled).toBe(false));
    fireEvent.keyDown(trigger, { key: "Enter" });
    fireEvent.keyDown(await screen.findByRole("option", { name: "Alpha" }), { key: "Enter" });
    fireEvent.click(within(dialog).getByRole("radio", { name: "Operator" }));
    fireEvent.click(within(dialog).getByRole("button", { name: "Add access" }));

    expect(await screen.findByText("Access saved.")).toBeTruthy();
    expect(sent["PUT /api/users/sa1/grants"]).toEqual({
      scope: "env",
      envId: "env-a",
      role: "operator",
      extras: [],
    });
  });

  it("scrolls the Access card into view when the page is opened with the hash access", async () => {
    renderAt(`${PAGE}#access`);
    const heading = await screen.findByRole("heading", { level: 3, name: "Access" });
    await waitFor(() => expect(scrolled).toContain(heading.closest("section")));
  });
});

describe("the Teams card of a service account", () => {
  it("shows the user page's empty state and lists the teams the account is not in", async () => {
    renderAt(PAGE);
    const heading = await screen.findByRole("heading", { level: 3, name: "Teams" });
    const card = heading.closest("section") as HTMLElement;
    expect(card.id).toBe("teams");
    expect(within(card).getByText("ci-deploy isn't in any team.")).toBeTruthy();
    // After Access.
    const access = screen.getByRole("heading", { level: 3, name: "Access" }).closest("section");
    expect(
      (access as HTMLElement).compareDocumentPosition(card) & Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
    fireEvent.click(within(card).getByRole("button", { name: "Add to team" }));
    const options = await screen.findAllByRole("option");
    expect(options.map((o) => o.textContent)).toEqual(["ops", "dev"]);
  });

  it("adds the account to a team by its ID and reads the service-account queries again, not the users'", async () => {
    renderAt(PAGE);
    const heading = await screen.findByRole("heading", { level: 3, name: "Teams" });
    const card = heading.closest("section") as HTMLElement;
    fireEvent.click(within(card).getByRole("button", { name: "Add to team" }));
    fireEvent.click(await screen.findByRole("option", { name: "ops" }));
    expect(await screen.findByText("ci-deploy added to ops.")).toBeTruthy();
    expect(sent["POST /api/teams/t1/members"]).toEqual({ userIds: ["sa1"] });
    // The detail now lists the team as a link.
    const link = await within(card).findByRole("link", { name: "ops" });
    expect(link.getAttribute("href")).toBe("/settings/access/teams/t1");
    expect(seen.filter((x) => x === "GET /api/service-accounts/sa1").length).toBeGreaterThan(1);
    expect(seen.some((x) => x === "GET /api/users/sa1" || x === "GET /api/users")).toBe(false);
  });
});

async function detailsCard() {
  const details = await screen.findByRole("region", { name: "Details" });
  const save = within(details).getByRole("button", { name: "Save description" });
  const field = within(details).getByLabelText("Description") as HTMLTextAreaElement;
  return { details, save, field };
}

describe("the description of a service account", () => {
  it("shows the saved description in a three-row field and keeps Save unavailable until it differs", async () => {
    renderAt(PAGE);
    const { save, field } = await detailsCard();
    expect(field.value).toBe("Nightly deploys from CI");
    expect(field.rows).toBe(3);
    expect(field.className).toContain("resize-none");
    expect(save.getAttribute("aria-disabled")).toBe("true");
    expect(save.className).toContain("max-md:w-full");

    fireEvent.click(save);
    expect(seen).not.toContain("PATCH /api/service-accounts/sa1");

    fireEvent.change(field, { target: { value: "Nightly deploys" } });
    expect(save.getAttribute("aria-disabled")).toBe("false");
    // Back to the saved value: nothing to save again.
    fireEvent.change(field, { target: { value: "Nightly deploys from CI" } });
    expect(save.getAttribute("aria-disabled")).toBe("true");
  });

  it("saves the description with the version, toasts, shows the saved value and reads the list again", async () => {
    renderAt(PAGE);
    const { save, field } = await detailsCard();
    write = () => {
      account = accountBody({ description: "Deploys", updatedAt: "2026-10-08T10:00:00Z" });
      return Response.json(account);
    };
    fireEvent.change(field, { target: { value: "  Deploys  " } });
    fireEvent.click(save);
    expect(await screen.findByText("Description saved.")).toBeTruthy();
    expect(sent["PATCH /api/service-accounts/sa1"]).toEqual({
      description: "Deploys",
      updatedAt: "2026-10-07T10:00:00.123456789Z",
    });
    await waitFor(() => expect(field.value).toBe("Deploys"));
    await waitFor(() => expect(save.getAttribute("aria-disabled")).toBe("true"));
    // The list key is invalidated, and the detail sits under it, so the page reads the account
    // again too.
    await waitFor(() =>
      expect(seen.filter((x) => x === "GET /api/service-accounts/sa1").length).toBeGreaterThan(1),
    );
  });

  it("says the account changed on a stale save and reads it again", async () => {
    renderAt(PAGE);
    const { save, field } = await detailsCard();
    write = () => problem(409, "stale_change");
    const before = seen.filter((x) => x === "GET /api/service-accounts/sa1").length;
    fireEvent.change(field, { target: { value: "Other" } });
    fireEvent.click(save);
    expect(
      await screen.findByText(
        "This changed while you were looking at it. Reload the page and try again.",
      ),
    ).toBeTruthy();
    await waitFor(() =>
      expect(seen.filter((x) => x === "GET /api/service-accounts/sa1").length).toBeGreaterThan(
        before,
      ),
    );
    // What was typed stays for the next try.
    expect(field.value).toBe("Other");
  });

  it("refuses 201 characters on submit with a field error and sends nothing", async () => {
    renderAt(PAGE);
    const { details, save, field } = await detailsCard();
    fireEvent.change(field, { target: { value: "x".repeat(201) } });
    fireEvent.click(save);
    expect(await within(details).findByText("Use 200 characters or fewer.")).toBeTruthy();
    expect(field.getAttribute("aria-invalid")).toBe("true");
    expect(seen).not.toContain("PATCH /api/service-accounts/sa1");
    // 200 is fine.
    fireEvent.change(field, { target: { value: "x".repeat(200) } });
    fireEvent.click(save);
    await waitFor(() => expect(seen).toContain("PATCH /api/service-accounts/sa1"));
  });

  it("shows No description in muted text for an empty description and keeps the field", async () => {
    account = accountBody({ description: "" });
    renderAt(PAGE);
    const { details, field } = await detailsCard();
    const empty = within(details).getByText("No description");
    expect(empty.className).toContain("text-muted-foreground");
    expect(field.value).toBe("");
    fireEvent.change(field, { target: { value: "Now described" } });
    expect(field.value).toBe("Now described");
  });

  it("shows a failed save in the card", async () => {
    renderAt(PAGE);
    const { save, field } = await detailsCard();
    write = () => problem(500, "internal");
    fireEvent.change(field, { target: { value: "Other" } });
    fireEvent.click(save);
    expect(await screen.findByText(/Couldn't save the description/)).toBeTruthy();
  });
});

describe("the Account card of a service account", () => {
  it("is the last card and offers Disable and Delete for an active account, never Enable", async () => {
    renderAt(PAGE);
    const heading = await screen.findByRole("heading", { level: 3, name: "Account" });
    const card = heading.closest("section") as HTMLElement;
    expect(card.id).toBe("account");
    expect(
      within(card)
        .getAllByRole("button")
        .map((b) => b.textContent),
    ).toEqual(["Disable service account", "Delete service account…"]);
    const teams = screen.getByRole("heading", { level: 3, name: "Teams" }).closest("section");
    expect(
      (teams as HTMLElement).compareDocumentPosition(card) & Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
  });

  it("offers Enable and Delete for a disabled account, never Disable", async () => {
    account = accountBody({ status: "disabled" });
    renderAt(PAGE);
    const heading = await screen.findByRole("heading", { level: 3, name: "Account" });
    const card = heading.closest("section") as HTMLElement;
    expect(
      within(card)
        .getAllByRole("button")
        .map((b) => b.textContent),
    ).toEqual(["Enable service account", "Delete service account…"]);
  });

  it("enables at once with a toast and the page shows Active", async () => {
    account = accountBody({ status: "disabled" });
    renderAt(PAGE);
    const heading = await screen.findByRole("heading", { level: 3, name: "Account" });
    const card = heading.closest("section") as HTMLElement;
    write = () => {
      account = accountBody({ status: "active" });
      return Response.json(account);
    };
    fireEvent.click(within(card).getByRole("button", { name: "Enable service account" }));
    expect(await screen.findByText("ci-deploy is enabled.")).toBeTruthy();
    expect(seen).toContain("POST /api/service-accounts/sa1/enable");
    expect(
      await within(card).findByRole("button", { name: "Disable service account" }),
    ).toBeTruthy();
  });

  it("disables after the confirmation, naming the live tokens", async () => {
    account = accountBody({ liveTokens: 2 });
    renderAt(PAGE);
    const heading = await screen.findByRole("heading", { level: 3, name: "Account" });
    const card = heading.closest("section") as HTMLElement;
    fireEvent.click(within(card).getByRole("button", { name: "Disable service account" }));
    const dialog = await screen.findByRole("alertdialog", { name: "Disable ci-deploy?" });
    expect(within(dialog).getByText("2 live tokens stop working.")).toBeTruthy();
    expect(seen).not.toContain("POST /api/service-accounts/sa1/disable");
    write = () => {
      account = accountBody({ status: "disabled" });
      return Response.json(account);
    };
    fireEvent.click(within(dialog).getByRole("button", { name: "Disable service account" }));
    await waitFor(() => expect(seen).toContain("POST /api/service-accounts/sa1/disable"));
    expect(
      await within(card).findByRole("button", { name: "Enable service account" }),
    ).toBeTruthy();
    expect(screen.queryByRole("alertdialog")).toBeNull();
  });

  it("deletes after the confirmation, removes the detail query and goes to the list", async () => {
    const router = renderAt(PAGE);
    const heading = await screen.findByRole("heading", { level: 3, name: "Account" });
    const card = heading.closest("section") as HTMLElement;
    fireEvent.click(within(card).getByRole("button", { name: "Delete service account…" }));
    const dialog = await screen.findByRole("alertdialog", { name: "Delete ci-deploy?" });
    write = () => new Response(null, { status: 204 });
    fireEvent.click(within(dialog).getByRole("button", { name: "Delete service account" }));
    await waitFor(() =>
      expect(router.state.location.pathname).toBe("/settings/access/service-accounts"),
    );
    expect(seen).toContain("DELETE /api/service-accounts/sa1");
    expect(queryClient.getQueryData(["service-accounts", "sa1"])).toBeUndefined();
    expect(await screen.findByText("ci-deploy was deleted.")).toBeTruthy();
  });
});

function problem(status: number, type: string, errors: Array<Record<string, unknown>> = []) {
  return Response.json(
    { status, type, title: "x", detail: "x", ...(errors.length > 0 ? { errors } : {}) },
    { status },
  );
}

describe("createServiceAccount", () => {
  it("maps 201 to ok with the account and sends the name and the description", async () => {
    write = () => Response.json(accountBody({ id: "sa9", name: "new-one" }), { status: 201 });
    const result = await createServiceAccount({ name: "new-one", description: "For CI" });
    expect(result.kind).toBe("ok");
    if (result.kind === "ok") expect(result.account.id).toBe("sa9");
    expect(sent["POST /api/service-accounts"]).toEqual({ name: "new-one", description: "For CI" });
  });

  it("leaves an empty description out of the request", async () => {
    write = () => Response.json(accountBody(), { status: 201 });
    await createServiceAccount({ name: "new-one", description: "" });
    expect(sent["POST /api/service-accounts"]).toEqual({ name: "new-one" });
  });

  it("maps 409 username_taken and username_reserved", async () => {
    write = () => problem(409, "username_taken");
    expect(await createServiceAccount({ name: "x1x", description: "" })).toEqual({ kind: "taken" });
    write = () => problem(409, "username_reserved");
    expect(await createServiceAccount({ name: "x1x", description: "" })).toEqual({
      kind: "reserved",
    });
  });

  it("maps 422 on body.name to invalid, on body.description to descriptionTooLong, and both when both", async () => {
    const nameField = { location: "body.name", message: "invalid_username", value: "SECRET-NAME" };
    const descField = {
      location: "body.description",
      message: "description_too_long",
      value: "SECRET-DESC",
    };
    write = () => problem(422, "validation", [nameField]);
    expect(await createServiceAccount({ name: "!", description: "" })).toEqual({
      kind: "invalid",
      descriptionTooLong: false,
    });
    write = () => problem(422, "validation", [descField]);
    expect(await createServiceAccount({ name: "fine", description: "d" })).toEqual({
      kind: "descriptionTooLong",
    });
    write = () => problem(422, "validation", [nameField, descField]);
    const both = await createServiceAccount({ name: "!", description: "d" });
    expect(both).toEqual({ kind: "invalid", descriptionTooLong: true });
    // A field's value is the submitted input and never travels on.
    expect(JSON.stringify(both)).not.toContain("SECRET");
  });

  it("maps 429 to rateLimited, another failure to error and a network failure to unreachable", async () => {
    write = () => problem(429, "too_many_requests");
    expect(await createServiceAccount({ name: "x1x", description: "" })).toEqual({
      kind: "rateLimited",
    });
    write = () => problem(500, "internal");
    expect(await createServiceAccount({ name: "x1x", description: "" })).toEqual({ kind: "error" });
    write = () => {
      throw new TypeError("network down");
    };
    expect(await createServiceAccount({ name: "x1x", description: "" })).toEqual({
      kind: "unreachable",
    });
  });
});

describe("updateServiceAccount, disable, enable and delete", () => {
  it("updateServiceAccount sends only the description and the version, and maps 200 to ok", async () => {
    write = () => Response.json(accountBody({ description: "New" }));
    const result = await updateServiceAccount("sa1", {
      description: "New",
      updatedAt: "2026-10-07T10:00:00.123456789Z",
    });
    expect(result.kind).toBe("ok");
    if (result.kind === "ok") expect(result.account.description).toBe("New");
    expect(sent["PATCH /api/service-accounts/sa1"]).toEqual({
      description: "New",
      updatedAt: "2026-10-07T10:00:00.123456789Z",
    });
  });

  it("updateServiceAccount maps 409 stale_change to stale and 404 to gone", async () => {
    const change = { description: "x", updatedAt: "2026-10-07T10:00:00Z" };
    write = () => problem(409, "stale_change");
    expect(await updateServiceAccount("sa1", change)).toEqual({ kind: "stale" });
    write = () => problem(404, "service_account_not_found");
    expect(await updateServiceAccount("sa1", change)).toEqual({ kind: "gone" });
    write = () =>
      problem(422, "validation", [
        { location: "body.description", message: "description_too_long" },
      ]);
    expect(await updateServiceAccount("sa1", change)).toEqual({ kind: "descriptionTooLong" });
    write = () => problem(500, "internal");
    expect(await updateServiceAccount("sa1", change)).toEqual({ kind: "error" });
  });

  it("disableServiceAccount and enableServiceAccount map 200 to ok with the account and 404 to gone", async () => {
    write = () => Response.json(accountBody({ status: "disabled" }));
    const disabled = await disableServiceAccount("sa1");
    expect(disabled.kind).toBe("ok");
    if (disabled.kind === "ok") expect(disabled.account.status).toBe("disabled");
    expect(seen).toContain("POST /api/service-accounts/sa1/disable");

    write = () => Response.json(accountBody({ status: "active" }));
    const enabled = await enableServiceAccount("sa1");
    expect(enabled.kind).toBe("ok");
    expect(seen).toContain("POST /api/service-accounts/sa1/enable");

    write = () => problem(404, "service_account_not_found");
    expect(await disableServiceAccount("sa1")).toEqual({ kind: "gone" });
    expect(await enableServiceAccount("sa1")).toEqual({ kind: "gone" });
    write = () => problem(500, "internal");
    expect(await disableServiceAccount("sa1")).toEqual({ kind: "error" });
    expect(await enableServiceAccount("sa1")).toEqual({ kind: "error" });
  });

  it("deleteServiceAccount maps 204 to ok and 404 to gone", async () => {
    write = () => new Response(null, { status: 204 });
    expect(await deleteServiceAccount("sa1")).toEqual({ kind: "ok" });
    expect(seen).toContain("DELETE /api/service-accounts/sa1");
    write = () => problem(404, "service_account_not_found");
    expect(await deleteServiceAccount("sa1")).toEqual({ kind: "gone" });
    write = () => problem(500, "internal");
    expect(await deleteServiceAccount("sa1")).toEqual({ kind: "error" });
  });
});
