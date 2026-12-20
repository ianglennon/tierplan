// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  Outlet,
  RouterProvider,
} from "@tanstack/react-router";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { useState } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import { serviceAccountsQuery } from "@/api/service-accounts";
import { Toaster } from "@/components/ui/sonner";
import { CreateServiceAccountDialog } from "@/features/access/create-service-account-dialog";
import "@/i18n";

interface Sent {
  path: string;
  method: string;
  body?: Record<string, unknown>;
}

let sent: Sent[];
let answer: (body: Record<string, unknown>) => Response | Promise<Response>;

function created(name: string, description = ""): Response {
  return Response.json(
    {
      id: "sa9",
      name,
      description,
      status: "active",
      teamCount: 0,
      liveTokens: 0,
      createdBy: "ada",
      createdByDeleted: false,
      createdAt: "2026-12-17T10:00:00Z",
    },
    { status: 201 },
  );
}

function problem(status: number, type: string, errors?: { location: string; message: string }[]) {
  return Response.json({ status, type, title: type, detail: type, errors }, { status });
}

beforeEach(() => {
  sent = [];
  setCsrfToken("csrf");
  answer = (body) => created(String(body.name), String(body.description ?? ""));
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      const entry: Sent = { path, method: req.method };
      if (req.method === "POST") entry.body = await req.clone().json();
      sent.push(entry);
      if (path === "/api/service-accounts" && req.method === "POST")
        return answer(entry.body ?? {});
      if (path === "/api/service-accounts") return Response.json({ items: [] });
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  queryClient.clear();
  setCsrfToken(null);
});

function Harness({ onClosed }: { onClosed?: () => void }) {
  const [open, setOpen] = useState(true);
  return (
    <>
      <button type="button" onClick={() => setOpen(true)}>
        reopen
      </button>
      <CreateServiceAccountDialog
        open={open}
        onOpenChange={(next) => {
          setOpen(next);
          if (!next) onClosed?.();
        }}
      />
      <Outlet />
    </>
  );
}

// The dialog navigates on success, so it renders inside a router that has the account page's
// address.
async function renderDialog(onClosed?: () => void) {
  queryClient.setQueryData(serviceAccountsQuery.queryKey, []);
  const root = createRootRoute({
    component: () => <Harness onClosed={onClosed} />,
    notFoundComponent: () => null,
  });
  const page = createRoute({
    getParentRoute: () => root,
    path: "/settings/access/service-accounts/$id",
    component: () => <p>landed on the account page</p>,
  });
  const router = createRouter({
    routeTree: root.addChildren([page]),
    history: createMemoryHistory({ initialEntries: ["/"] }),
  });
  render(
    <QueryClientProvider client={queryClient}>
      <RouterProvider router={router} />
      <Toaster />
    </QueryClientProvider>,
  );
  await screen.findByRole("dialog", { name: "Create service account" });
  return router;
}

const field = (label: string) => screen.getByLabelText(label) as HTMLInputElement;
const submit = () =>
  fireEvent.click(screen.getByRole("button", { name: "Create service account" }));
const posts = () => sent.filter((s) => s.path === "/api/service-accounts" && s.method === "POST");

function fill(name: string, description?: string) {
  fireEvent.change(field("Name"), { target: { value: name } });
  if (description !== undefined) {
    fireEvent.change(field("Description (optional)"), { target: { value: description } });
  }
}

describe("CreateServiceAccountDialog", () => {
  it("creates the account, closes, toasts, refreshes the list and opens the page at its Access card", async () => {
    const onClosed = vi.fn();
    const router = await renderDialog(onClosed);
    await screen.findByRole("dialog", { name: "Create service account" });
    // It says plainly that the account cannot sign in, and shows both helpers.
    expect(screen.getByText(/It can't sign in and has no password/)).toBeTruthy();
    expect(screen.getByText(/Users and service accounts share one set of names/)).toBeTruthy();
    expect(screen.getByText(/What it is for, such as nightly deploys from CI/)).toBeTruthy();

    fill("CI-Deploy", " Nightly deploys ");
    submit();

    expect(await screen.findByText("landed on the account page")).toBeTruthy();
    expect(posts()).toHaveLength(1);
    expect(posts()[0]?.body).toEqual({ name: "ci-deploy", description: "Nightly deploys" });
    expect(router.state.location.pathname).toBe("/settings/access/service-accounts/sa9");
    expect(router.state.location.hash).toBe("access");
    expect(await screen.findByText("ci-deploy was created. Give it access next.")).toBeTruthy();
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(onClosed).toHaveBeenCalledTimes(1);
    expect(queryClient.getQueryState(serviceAccountsQuery.queryKey)?.isInvalidated).toBe(true);
  });

  it("leaves the description out of the request when it is empty", async () => {
    await renderDialog();
    fill("backup");
    submit();
    await screen.findByText("landed on the account page");
    expect(posts()[0]?.body).toEqual({ name: "backup" });
  });

  it("never shows an invite link or a password field", async () => {
    await renderDialog();
    const dialog = await screen.findByRole("dialog", { name: "Create service account" });
    expect(dialog.querySelector('input[type="password"]')).toBeNull();
    fill("backup");
    submit();
    await screen.findByText("landed on the account page");
    expect(screen.queryByRole("button", { name: /link/i })).toBeNull();
    expect(document.body.textContent).not.toMatch(/invite#|#token=/);
  });

  it("starts at an empty form after Discard draft", async () => {
    const onClosed = vi.fn();
    await renderDialog(onClosed);
    fill("half-typed", "some words");
    fireEvent.click(screen.getByRole("button", { name: "Discard draft" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(onClosed).toHaveBeenCalledTimes(1);
    expect(posts()).toHaveLength(0);
    fireEvent.click(screen.getByText("reopen"));
    await screen.findByRole("dialog", { name: "Create service account" });
    expect(field("Name").value).toBe("");
    expect(field("Description (optional)").value).toBe("");
  });

  it("has a Textarea for the description with three rows and no resize", async () => {
    await renderDialog();
    await screen.findByRole("dialog");
    const area = field("Description (optional)");
    expect(area.tagName).toBe("TEXTAREA");
    expect(area.getAttribute("rows")).toBe("3");
    expect(area.className).toContain("resize-none");
    expect(area.className).toContain("h-auto");
    expect(field("Name").getAttribute("autocapitalize")).toBe("none");
    expect(field("Name").getAttribute("spellcheck")).toBe("false");
  });
});

describe("CreateServiceAccountDialog validation", () => {
  it("shows no error before the first submit, however the name is typed", async () => {
    await renderDialog();
    await screen.findByRole("dialog");
    fill("a");
    expect(screen.queryByText(/Use 3 to 32 characters/)).toBeNull();
    expect(field("Name").getAttribute("aria-invalid")).toBe("false");
  });

  it("shows the name rule on an empty name and sends nothing", async () => {
    await renderDialog();
    await screen.findByRole("dialog");
    submit();
    expect(
      await screen.findByText("Use 3 to 32 characters: letters, numbers, dot, dash or underscore."),
    ).toBeTruthy();
    expect(field("Name").getAttribute("aria-invalid")).toBe("true");
    expect(posts()).toHaveLength(0);
  });

  it("accepts a name with an empty description", async () => {
    await renderDialog();
    fill("ci", "");
    submit();
    expect(await screen.findByText("Use 3 to 32 characters", { exact: false })).toBeTruthy();
    fill("cid", "");
    submit();
    await screen.findByText("landed on the account page");
    expect(posts()).toHaveLength(1);
  });

  it("refuses a description over 200 characters on submit and sends nothing", async () => {
    await renderDialog();
    fill("ci-deploy", "d".repeat(201));
    submit();
    expect(await screen.findByText("Use 200 characters or fewer.")).toBeTruthy();
    expect(field("Description (optional)").getAttribute("aria-invalid")).toBe("true");
    expect(posts()).toHaveLength(0);
  });

  it("takes a description of exactly 200 characters", async () => {
    await renderDialog();
    fill("ci-deploy", "d".repeat(200));
    submit();
    await screen.findByText("landed on the account page");
    expect(String(posts()[0]?.body?.description).length).toBe(200);
  });
});

describe("CreateServiceAccountDialog errors", () => {
  it("shows a taken name on the Name field, keeps the dialog and the draft, and focuses Name", async () => {
    answer = () => problem(409, "username_taken");
    await renderDialog();
    fill("alice", "keep me");
    submit();

    const error = await screen.findByText("That name is already taken.");
    expect(error).toBeTruthy();
    expect(screen.getByRole("dialog", { name: "Create service account" })).toBeTruthy();
    expect(field("Name").getAttribute("aria-invalid")).toBe("true");
    await waitFor(() => expect(document.activeElement).toBe(field("Name")));
    expect(field("Description (optional)").value).toBe("keep me");
    expect(document.querySelector("[data-sonner-toast]")).toBeNull();
  });

  it("says a deleted account's name cannot be used again", async () => {
    answer = () => problem(409, "username_reserved");
    await renderDialog();
    fill("gone");
    submit();
    expect(
      await screen.findByText("That name belonged to a deleted account and can't be used again."),
    ).toBeTruthy();
    await waitFor(() => expect(document.activeElement).toBe(field("Name")));
  });

  it("marks the name when the server refuses it", async () => {
    answer = () => problem(422, "validation_failed", [{ location: "body.name", message: "x" }]);
    await renderDialog();
    fill("alice");
    submit();
    expect(
      await screen.findByText("Use 3 to 32 characters: letters, numbers, dot, dash or underscore."),
    ).toBeTruthy();
    expect(field("Name").getAttribute("aria-invalid")).toBe("true");
    expect(field("Description (optional)").getAttribute("aria-invalid")).toBe("false");
  });

  it("marks the description alone when only it is refused", async () => {
    answer = () =>
      problem(422, "validation_failed", [{ location: "body.description", message: "x" }]);
    await renderDialog();
    fill("alice", "d");
    submit();
    expect(await screen.findByText("Use 200 characters or fewer.")).toBeTruthy();
    expect(field("Name").getAttribute("aria-invalid")).toBe("false");
    expect(field("Description (optional)").getAttribute("aria-invalid")).toBe("true");
  });

  it("marks both fields when the server refuses both", async () => {
    answer = () =>
      problem(422, "validation_failed", [
        { location: "body.name", message: "x" },
        { location: "body.description", message: "x" },
      ]);
    await renderDialog();
    fill("alice", "d");
    submit();
    await screen.findByText("Use 200 characters or fewer.");
    expect(field("Name").getAttribute("aria-invalid")).toBe("true");
    expect(field("Description (optional)").getAttribute("aria-invalid")).toBe("true");
  });

  it("shows other failures in an alert above the form", async () => {
    answer = () => problem(500, "about:blank");
    await renderDialog();
    fill("alice");
    submit();
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toBe(
      "Something went wrong on the server. Try again, and check the TierPlan logs if it keeps happening.",
    );
    expect(screen.getByRole("dialog", { name: "Create service account" })).toBeTruthy();
  });

  it("says the server cannot be reached when the request fails", async () => {
    answer = () => {
      throw new TypeError("network down");
    };
    await renderDialog();
    fill("alice");
    submit();
    expect((await screen.findByRole("alert")).textContent).toBe(
      "Can't reach TierPlan. Check your connection and try again.",
    );
  });
});

describe("CreateServiceAccountDialog while creating", () => {
  it("shows the spinner and pending label, disables the fields, ignores Esc and Discard and sends one request", async () => {
    let release: (r: Response) => void = () => undefined;
    answer = () => new Promise<Response>((resolve) => (release = resolve));
    await renderDialog();
    fill("alice", "words");
    submit();

    const pending = await screen.findByRole("button", { name: "Creating…" });
    expect(pending.querySelector('[data-slot="spinner"], svg')).toBeTruthy();
    expect(field("Name").matches(":disabled")).toBe(true);
    expect(field("Description (optional)").matches(":disabled")).toBe(true);
    expect(screen.getByRole("button", { name: "Discard draft" }).matches(":disabled")).toBe(true);
    fireEvent.click(pending);
    fireEvent.submit(pending.closest("form") as HTMLFormElement);
    expect(posts()).toHaveLength(1);

    fireEvent.keyDown(screen.getByRole("dialog"), { key: "Escape" });
    expect(screen.getByRole("dialog")).toBeTruthy();

    release(created("alice"));
    await screen.findByText("landed on the account page");
    expect(posts()).toHaveLength(1);
  });

  it("creates nothing until the button is pressed", async () => {
    await renderDialog();
    expect(sent.some((s) => s.method === "POST")).toBe(false);
  });
});
