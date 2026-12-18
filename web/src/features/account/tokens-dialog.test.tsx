// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider, useQuery } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { useState } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { api, setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import { TOKEN_WARNINGS_KEY } from "@/api/warnings";
import { Toaster } from "@/components/ui/sonner";
import { TooltipProvider } from "@/components/ui/tooltip";
import { UserMenu } from "@/components/user-menu";
import { TokensDialog } from "@/features/account/tokens-dialog";
import "@/i18n";

function token(over: Record<string, unknown> = {}) {
  return {
    id: "t".repeat(32),
    name: "Homepage",
    hint: "tpu_…k2JK",
    mode: "read",
    envScope: "all",
    createdAt: new Date().toISOString(),
    expired: false,
    ...over,
  };
}

let tokens: Array<Record<string, unknown>>;
let enabled: boolean;
let writesEnabled: boolean;
// The overlap length the list reports, in seconds.
let overlapSeconds: number;
let listStatus: number;
// When set, the list answers only once this resolves.
let listGate: Promise<void> | null;
let revoke: (id: string) => Response | Promise<Response>;
// What a rotate is answered with.
let rotate: (id: string) => Response | Promise<Response>;
// What a create is answered with.
let create: () => Response | Promise<Response>;
// An obviously fake 53-character secret.
const SECRET = `tpu_${"FAKETOKEN".repeat(6).slice(0, 49)}`;
let calls: string[];
let csrfSeen: Array<string | null>;
// How many times the bell's token warnings were read.
let warningReads: number;

beforeEach(() => {
  tokens = [token()];
  enabled = true;
  writesEnabled = true;
  overlapSeconds = 3600;
  listStatus = 200;
  listGate = null;
  calls = [];
  csrfSeen = [];
  warningReads = 0;
  revoke = (id) => {
    tokens = tokens.filter((t) => t.id !== id);
    return new Response(null, { status: 204 });
  };
  create = () => Response.json({}, { status: 404 });
  rotate = (id) =>
    Response.json({
      token: tokens.find((t) => t.id === id) ?? token({ id }),
      secret: SECRET,
      previousUntil: new Date(Date.now() + 3_600_000).toISOString(),
    });
  setCsrfToken("csrf-1");
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      calls.push(`${req.method} ${path}`);
      if (req.method !== "GET") csrfSeen.push(req.headers.get("X-CSRF-Token"));
      if (path === "/api/me/tokens" && req.method === "GET") {
        if (listGate) await listGate;
        return listStatus === 200
          ? Response.json({
              apiTokensEnabled: enabled,
              apiTokenWritesEnabled: writesEnabled,
              rotationOverlapSeconds: overlapSeconds,
              tokens,
            })
          : Response.json({ title: "boom" }, { status: listStatus });
      }
      if (path === "/api/me/warnings" && req.method === "GET") {
        warningReads += 1;
        return Response.json({ items: [] });
      }
      if (path === "/api/me/tokens" && req.method === "POST") return create();
      const rotating = /^\/api\/me\/tokens\/([^/]+)\/rotate$/.exec(path);
      if (rotating?.[1] && req.method === "POST") return rotate(rotating[1]);
      const one = /^\/api\/me\/tokens\/([^/]+)$/.exec(path);
      if (one?.[1] && req.method === "DELETE") return revoke(one[1]);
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

function renderDialog(onOpenChange = vi.fn()) {
  render(
    <QueryClientProvider client={queryClient}>
      <TooltipProvider>
        <TokensDialog open onOpenChange={onOpenChange} />
        <Toaster />
      </TooltipProvider>
    </QueryClientProvider>,
  );
  return onOpenChange;
}

const dialog = () => screen.findByRole("dialog", { name: "API tokens" });
const createButton = (d: HTMLElement) =>
  within(d).getByRole("button", { name: "Create token" }) as HTMLButtonElement;
const ACCOUNT_NOTE =
  "If your account is disabled, your tokens stop working. They work again when it is enabled. To stop a token for good, revoke it.";

function renderMenu() {
  render(
    <QueryClientProvider client={queryClient}>
      <TooltipProvider>
        <UserMenu username="ada" instanceAdmin={false} />
        <Toaster />
      </TooltipProvider>
    </QueryClientProvider>,
  );
}

describe("the API tokens dialog from the user menu (D-17)", () => {
  it("menu opens the dialog and lists my token", async () => {
    renderMenu();
    fireEvent.keyDown(screen.getByRole("button", { name: "User menu" }), { key: "Enter" });
    const items = (await screen.findAllByRole("menuitem")).map((i) => i.textContent);
    // Between Sessions and Change password.
    expect(items.indexOf("API tokens")).toBe(items.indexOf("Sessions") + 1);
    expect(items.indexOf("Change password")).toBe(items.indexOf("API tokens") + 1);

    fireEvent.click(screen.getByRole("menuitem", { name: "API tokens" }));

    const d = await screen.findByRole("dialog", { name: "API tokens" });
    expect(await within(d).findByText("Homepage")).toBeTruthy();
    expect(within(d).getByText("tpu_…k2JK")).toBeTruthy();
    expect(within(d).getByText("Read-only")).toBeTruthy();
    await waitFor(() => expect(within(d).getByText("Never used")).toBeTruthy());
  });
});

describe("the token list states", () => {
  it("shows the Empty block, the hint and no table when there are no live tokens (UC-01, UC-32)", async () => {
    tokens = [];
    renderDialog();
    const d = await dialog();
    expect(await within(d).findByText("No API tokens")).toBeTruthy();
    expect(
      within(d).getByText(
        "Create a token to let a script or a dashboard such as Homepage connect to TierPlan.",
      ),
    ).toBeTruthy();
    expect(within(d).queryByRole("table")).toBeNull();
    expect(within(d).getByText(ACCOUNT_NOTE)).toBeTruthy();
  });

  it("shows four skeleton rows, aria-busy and a disabled Create token while loading (UC-02)", async () => {
    let release = () => {};
    listGate = new Promise<void>((resolve) => {
      release = resolve;
    });
    renderDialog();
    const d = await dialog();
    const table = within(d).getByRole("table", { name: "API tokens" });
    expect(table.getAttribute("aria-busy")).toBe("true");
    expect(within(table).getAllByRole("row")).toHaveLength(5); // the header and four skeletons
    expect(within(d).getByRole("status").textContent).toBe("Loading tokens");
    expect(createButton(d).disabled).toBe(true);
    expect(within(d).getByText(ACCOUNT_NOTE)).toBeTruthy();

    release();
    await within(d).findByText("Homepage");
    expect(within(d).getByRole("table").getAttribute("aria-busy")).toBeNull();
  });

  it("shows a failed load as an alert with Retry in place of the table, and Retry reads it again (UC-03)", async () => {
    listStatus = 500;
    renderDialog();
    const d = await dialog();
    expect(await within(d).findByText("Couldn't load your tokens.")).toBeTruthy();
    expect(within(d).getByText("Check the connection and try again.")).toBeTruthy();
    expect(within(d).queryByRole("table")).toBeNull();
    expect(createButton(d).disabled).toBe(true);
    expect(within(d).getByText(ACCOUNT_NOTE)).toBeTruthy();

    listStatus = 200;
    fireEvent.click(within(d).getByRole("button", { name: "Retry" }));
    expect(await within(d).findByText("Homepage")).toBeTruthy();
    expect(within(d).queryByText("Couldn't load your tokens.")).toBeNull();
  });

  it("shows every column of a token, in the server's order (UC-04, UC-05)", async () => {
    tokens = [
      token({
        id: "a".repeat(32),
        name: "Dashboard",
        hint: "tpu_…AAAA",
        expiresAt: "2099-01-01T00:00:00Z",
        lastUsedAt: "2026-12-14T10:00:00Z",
        lastUsedIp: "203.0.113.5",
      }),
      token({ id: "b".repeat(32), name: "Old script", hint: "tpu_…BBBB" }),
      token({
        id: "c".repeat(32),
        name: "Lapsed",
        hint: "tpu_…CCCC",
        expiresAt: "2026-01-01T00:00:00Z",
        expired: true,
      }),
    ];
    renderDialog();
    const d = await dialog();
    await within(d).findByText("Dashboard");
    for (const h of [
      "Name",
      "Access",
      "Environments",
      "Created",
      "Expires",
      "Last used",
      "Last IP address",
      "Actions",
    ]) {
      expect(within(d).getByRole("columnheader", { name: h })).toBeTruthy();
    }
    const rows = within(d).getAllByRole("row").slice(1);
    expect(
      rows.map((r) => within(r).getByText(/^(Dashboard|Old script|Lapsed)$/).textContent),
    ).toEqual(["Dashboard", "Old script", "Lapsed"]);

    const [used, never, lapsed] = rows as [HTMLElement, HTMLElement, HTMLElement];
    expect(within(used).getByText("tpu_…AAAA")).toBeTruthy();
    expect(within(used).getByText("Read-only")).toBeTruthy();
    expect(within(used).getByText("All")).toBeTruthy();
    expect(within(used).getByText("203.0.113.5")).toBeTruthy();
    expect(within(used).queryByText("Never used")).toBeNull();
    expect(within(used).queryByText("Expired")).toBeNull();

    // Never used, never expires: the words, and a dash for the address.
    expect(within(never).getByText("Never used")).toBeTruthy();
    expect(within(never).getByText("Never")).toBeTruthy();
    expect(within(never).getByText("—")).toBeTruthy();

    // An expired token stays, muted, with its badge.
    expect(within(lapsed).getByText("Expired")).toBeTruthy();
    expect(lapsed.className).toContain("text-muted-foreground");
    expect(within(lapsed).getByRole("button", { name: "Revoke, Lapsed" })).toBeTruthy();
  });

  it("scrolls inside its wrapper and never hides a column (UC-06)", async () => {
    renderDialog();
    const d = await dialog();
    const table = await within(d).findByRole("table");
    const wrapper = table.parentElement as HTMLElement;
    expect(wrapper.className).toContain("max-h-80");
    expect(wrapper.className).toContain("overflow-x-auto");
    expect(wrapper.className).toContain("overflow-y-auto");
    for (const th of within(table).getAllByRole("columnheader")) {
      expect(th.className).not.toMatch(/\bhidden\b/);
    }
  });

  it("shows the hint as plain text, never a button", async () => {
    renderDialog();
    const d = await dialog();
    const hint = await within(d).findByText("tpu_…k2JK");
    expect(hint.closest("button")).toBeNull();
    expect(hint.closest("a")).toBeNull();
    const cell = hint.closest("td") as HTMLElement;
    expect(within(cell).queryByRole("button")).toBeNull();
    expect(within(cell).queryByRole("link")).toBeNull();
  });
});

describe("the switch-off notice and the account note", () => {
  it("shows the notice only once the list has loaded, with Create token disabled (UC-29)", async () => {
    enabled = false;
    let release = () => {};
    listGate = new Promise<void>((resolve) => {
      release = resolve;
    });
    renderDialog();
    const d = await dialog();
    expect(within(d).queryByText("API tokens are turned off")).toBeNull();

    release();
    expect(await within(d).findByText("API tokens are turned off")).toBeTruthy();
    expect(
      within(d).getByText(
        "An admin turned them off for this server. No token works until they are turned back on. You can still revoke your tokens.",
      ),
    ).toBeTruthy();
    expect(createButton(d).disabled).toBe(true);
    // Listing and revoking keep working while it is off.
    expect(within(d).getByRole("button", { name: "Revoke, Homepage" })).toBeTruthy();
    expect(within(d).getByText(ACCOUNT_NOTE)).toBeTruthy();
  });

  it("shows no notice while API tokens are on", async () => {
    renderDialog();
    const d = await dialog();
    await within(d).findByText("Homepage");
    expect(within(d).queryByText("API tokens are turned off")).toBeNull();
    expect(within(d).getByText(ACCOUNT_NOTE)).toBeTruthy();
  });
});

const WRITES_OFF_TITLE = "Write tokens are turned off";
const WRITES_OFF_BODY =
  "An admin turned them off for this server. Tokens that can write act as read-only for now. They work fully again when write tokens are turned back on.";
const WRITES_OFF_MARKER = "Acts as read-only while write tokens are off";

describe("the writes-off notice and the dialog cap (UC-41-34)", () => {
  it("shows the writes-off notice and the marker on a write token while API tokens are on and writes are off", async () => {
    writesEnabled = false;
    tokens = [token({ mode: "write", name: "Deployer" })];
    renderDialog();
    const d = await dialog();
    expect(await within(d).findByText(WRITES_OFF_TITLE)).toBeTruthy();
    expect(within(d).getByText(WRITES_OFF_BODY)).toBeTruthy();
    expect(within(d).getByText(WRITES_OFF_MARKER)).toBeTruthy();
    expect(within(d).queryByText("API tokens are turned off")).toBeNull();
    // The notice comes before the table.
    const notice = within(d).getByText(WRITES_OFF_TITLE);
    const table = within(d).getByRole("table");
    expect(notice.compareDocumentPosition(table) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(createButton(d).disabled).toBe(false);
  });

  it("shows no writes-off notice or marker while writes are on", async () => {
    tokens = [token({ mode: "write", name: "Deployer" })];
    renderDialog();
    const d = await dialog();
    await within(d).findByText("Deployer");
    expect(within(d).getByText("Read and write")).toBeTruthy();
    expect(within(d).queryByText(WRITES_OFF_TITLE)).toBeNull();
    expect(within(d).queryByText(WRITES_OFF_MARKER)).toBeNull();
  });

  it("shows only the API tokens notice when both switches are off, and no marker", async () => {
    enabled = false;
    writesEnabled = false;
    tokens = [token({ mode: "write", name: "Deployer" })];
    renderDialog();
    const d = await dialog();
    expect(await within(d).findByText("API tokens are turned off")).toBeTruthy();
    expect(within(d).getByText("Deployer")).toBeTruthy();
    expect(within(d).queryByText(WRITES_OFF_TITLE)).toBeNull();
    expect(within(d).queryByText(WRITES_OFF_BODY)).toBeNull();
    expect(within(d).queryByText(WRITES_OFF_MARKER)).toBeNull();
  });

  it("shows no writes-off notice while the list is still loading", async () => {
    writesEnabled = false;
    let release = () => {};
    listGate = new Promise<void>((resolve) => {
      release = resolve;
    });
    renderDialog();
    const d = await dialog();
    expect(within(d).queryByText(WRITES_OFF_TITLE)).toBeNull();
    release();
    expect(await within(d).findByText(WRITES_OFF_TITLE)).toBeTruthy();
  });

  it("shows the narrowed environments and the overlap line the list carries", async () => {
    tokens = [
      token({
        mode: "write",
        envScope: "listed",
        envs: [
          { id: "e1", name: "Production", reachable: true },
          { id: "e2", name: "Gone", reachable: false },
        ],
        previousUntil: new Date(Date.now() + 3_600_000).toISOString(),
      }),
    ];
    renderDialog();
    const d = await dialog();
    expect(await within(d).findByText("Production")).toBeTruthy();
    expect(within(d).getByText("No access now")).toBeTruthy();
    expect(within(d).getByText(/^Old secret works until /)).toBeTruthy();
  });

  it("caps the dialog's height and scrolls inside it", async () => {
    renderDialog();
    const d = await dialog();
    expect(d.className).toContain("max-h-[90svh]");
    expect(d.className).toContain("overflow-y-auto");
  });

  it("describes tokens with the Phase 41 copy", async () => {
    renderDialog();
    const d = await dialog();
    expect(
      within(d).getByText(
        "A token lets a script or dashboard use TierPlan as you. It can do only what you can do. You can limit it to reading, or to chosen environments.",
      ),
    ).toBeTruthy();
  });
});

describe("revoking a token (TOK-04)", () => {
  async function openConfirm() {
    renderDialog();
    const d = await dialog();
    await within(d).findByText("Homepage");
    fireEvent.click(within(d).getByRole("button", { name: "Revoke, Homepage" }));
    const confirm = await screen.findByRole("alertdialog", { name: "Revoke Homepage?" });
    return { d, confirm };
  }

  it("asks first, with Cancel focused, and sends nothing until Revoke token is pressed", async () => {
    const { confirm } = await openConfirm();
    expect(
      within(confirm).getByText(
        "Anything using this token stops working at once. Open live streams that use it end within 15 seconds. This can't be undone.",
      ),
    ).toBeTruthy();
    expect(document.activeElement).toBe(within(confirm).getByRole("button", { name: "Cancel" }));
    expect(calls.filter((c) => c.startsWith("DELETE"))).toEqual([]);

    fireEvent.click(within(confirm).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(calls.filter((c) => c.startsWith("DELETE"))).toEqual([]);
  });

  it("revokes with the CSRF token, toasts, reads the list again and drops the row", async () => {
    const { d, confirm } = await openConfirm();
    const before = calls.filter((c) => c === "GET /api/me/tokens").length;

    fireEvent.click(within(confirm).getByRole("button", { name: "Revoke token" }));

    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(calls).toContain(`DELETE /api/me/tokens/${"t".repeat(32)}`);
    expect(csrfSeen).toEqual(["csrf-1"]);
    expect(await screen.findByText("Token revoked.")).toBeTruthy();
    await waitFor(() =>
      expect(calls.filter((c) => c === "GET /api/me/tokens").length).toBeGreaterThan(before),
    );
    expect(await within(d).findByText("No API tokens")).toBeTruthy();
    expect(within(d).queryByText("Homepage")).toBeNull();
    // The row is gone, so focus goes to Create token.
    await waitFor(() => expect(document.activeElement).toBe(createButton(d)));
  });

  it("cannot be dismissed while the request runs, and every Revoke is disabled until it ends (UC-18)", async () => {
    let finish: (r: Response) => void = () => {};
    revoke = () =>
      new Promise<Response>((resolve) => {
        finish = resolve;
      });
    const { d, confirm } = await openConfirm();

    fireEvent.click(within(confirm).getByRole("button", { name: "Revoke token" }));
    await within(confirm).findByText("Revoking…");
    expect(
      (within(confirm).getByRole("button", { name: "Cancel" }) as HTMLButtonElement).disabled,
    ).toBe(true);
    expect(
      (within(confirm).getByRole("button", { name: /Revoking/ }) as HTMLButtonElement).disabled,
    ).toBe(true);
    fireEvent.keyDown(confirm, { key: "Escape" });
    expect(screen.getByRole("alertdialog")).toBeTruthy();
    expect(
      (
        within(d).getByRole("button", {
          name: "Revoke, Homepage",
          hidden: true,
        }) as HTMLButtonElement
      ).disabled,
    ).toBe(true);

    finish(new Response(null, { status: 204 }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
  });

  it("shows a failed revoke inside the confirmation and keeps it open (UC-19)", async () => {
    revoke = () => Response.json({ title: "boom" }, { status: 500 });
    const { d, confirm } = await openConfirm();

    fireEvent.click(within(confirm).getByRole("button", { name: "Revoke token" }));

    const alert = await within(confirm).findByRole("alert");
    expect(alert.textContent).toContain("Couldn't revoke that token.");
    expect(screen.getByRole("alertdialog")).toBeTruthy();
    expect(within(d).getByText("Homepage", { selector: "span" })).toBeTruthy();
    // It can be tried again, or backed out of.
    expect(
      (within(confirm).getByRole("button", { name: "Revoke token" }) as HTMLButtonElement).disabled,
    ).toBe(false);
    fireEvent.click(within(confirm).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
  });

  it("counts a 404 as revoked: closes, toasts and reads the list again (UC-19)", async () => {
    revoke = () => Response.json({ title: "gone" }, { status: 404 });
    const { confirm } = await openConfirm();

    fireEvent.click(within(confirm).getByRole("button", { name: "Revoke token" }));

    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(await screen.findByText("Token revoked.")).toBeTruthy();
    expect(calls.filter((c) => c === "GET /api/me/tokens").length).toBeGreaterThanOrEqual(2);
  });

  it("puts the whole name in the confirmation title so a long name can wrap (UC-20)", async () => {
    const name = "n".repeat(64);
    tokens = [token({ name })];
    renderDialog();
    const d = await dialog();
    await within(d).findAllByText(name);
    fireEvent.click(within(d).getByRole("button", { name: `Revoke, ${name}` }));
    const confirm = await screen.findByRole("alertdialog");
    const title = within(confirm).getByText(`Revoke ${name}?`);
    expect(title.className).toContain("wrap-anywhere");
  });
});

describe("rotating a token from its row (TOK-05)", () => {
  // The tracer: Rotate on a row opens the rotate view, the rotation shows the new secret once,
  // and Done goes back to the list with focus on that row's Rotate.
  it("rotates a token from its row", async () => {
    tokens = [token({ name: "ci" })];
    renderDialog();
    const d = await dialog();
    await within(d).findByText("ci");

    fireEvent.click(within(d).getByRole("button", { name: "Rotate, ci" }));
    expect(await within(d).findByText("Rotate ci")).toBeTruthy();
    expect(within(d).queryByRole("table")).toBeNull();

    fireEvent.click(within(d).getByRole("button", { name: "Rotate token" }));
    expect(await within(d).findByText("Token rotated")).toBeTruthy();
    expect(within(d).getByText(SECRET)).toBeTruthy();
    expect(calls).toContain(`POST /api/me/tokens/${"t".repeat(32)}/rotate`);

    fireEvent.click(within(d).getByRole("button", { name: "Done" }));
    const button = await within(d).findByRole("button", { name: "Rotate, ci" });
    expect(within(d).queryByText(SECRET)).toBeNull();
    await waitFor(() => expect(document.activeElement).toBe(button));
  });

  // The rotate form reads the overlap from the list, not from a constant of its own (IN-03): with a
  // 30 minute overlap a token that expires in 45 minutes does not end the old secret at its expiry.
  it("gives the rotate form the overlap the list reports", async () => {
    overlapSeconds = 1800;
    tokens = [token({ name: "ci", expiresAt: new Date(Date.now() + 45 * 60_000).toISOString() })];
    renderDialog();
    const d = await dialog();
    await within(d).findByText("ci");
    fireEvent.click(within(d).getByRole("button", { name: "Rotate, ci" }));
    expect(await within(d).findByText("Rotate ci")).toBeTruthy();
    expect(within(d).queryByText(/Keep the old secret working until/)).toBeNull();
  });

  it("lets a long name with no break point wrap in the rotate title (UC-41-26)", async () => {
    const name = "n".repeat(64);
    tokens = [token({ name })];
    renderDialog();
    const d = await dialog();
    await within(d).findAllByText(name);
    fireEvent.click(within(d).getByRole("button", { name: `Rotate, ${name}` }));
    const title = await within(d).findByText(`Rotate ${name}`);
    expect(title.className).toContain("wrap-anywhere");
  });

  const rotateBtn = (d: HTMLElement, name: string) =>
    within(d).getByRole("button", { name: `Rotate, ${name}` }) as HTMLButtonElement;
  const revokeBtn = (d: HTMLElement, name: string) =>
    within(d).getByRole("button", { name: `Revoke, ${name}` }) as HTMLButtonElement;
  const problem = (status: number, type: string) =>
    Response.json({ status, type, title: type, detail: "" }, { status });

  // A rotation that answers only when the test lets it.
  function holdRotate() {
    let finish: (r: Response) => void = () => {};
    rotate = () =>
      new Promise<Response>((resolve) => {
        finish = resolve;
      });
    return (r: Response) => finish(r);
  }

  async function openRotate(name = "ci") {
    tokens = [token({ name })];
    renderDialog();
    const d = await dialog();
    await within(d).findByText(name);
    fireEvent.click(rotateBtn(d, name));
    await within(d).findByRole("button", { name: "Rotate token" });
    return d;
  }

  it("shows the rotate title and description once, and no table, in the rotate view", async () => {
    const d = await openRotate();
    expect(within(d).getByText("Rotate ci")).toBeTruthy();
    expect(
      within(d).getAllByText(
        "Rotating makes a new secret. The name, access and environments stay the same.",
      ),
    ).toHaveLength(1);
    expect(within(d).queryByRole("button", { name: "Create token" })).toBeNull();
  });

  it("shows the rotated title and description, and the old secret row, once the rotation is done", async () => {
    const d = await openRotate();
    fireEvent.click(within(d).getByRole("button", { name: "Rotate token" }));
    expect(await within(d).findByText("Token rotated")).toBeTruthy();
    expect(
      within(d).getByText("Copy the new secret now. This is the only time TierPlan shows it."),
    ).toBeTruthy();
    expect(within(d).getByText("Old secret")).toBeTruthy();
    expect(within(d).getByText(/^Works until /)).toBeTruthy();
  });

  it("disables every Rotate while API tokens are off and leaves Revoke enabled (D-16)", async () => {
    enabled = false;
    tokens = [token({ name: "ci" }), token({ id: "u".repeat(32), name: "dash", mode: "write" })];
    renderDialog();
    const d = await dialog();
    await within(d).findByText("ci");
    expect(rotateBtn(d, "ci").disabled).toBe(true);
    expect(rotateBtn(d, "dash").disabled).toBe(true);
    expect(revokeBtn(d, "ci").disabled).toBe(false);
    expect(revokeBtn(d, "dash").disabled).toBe(false);
  });

  it("disables a write token's Rotate while writes are off, with its marker, and keeps a read token's enabled (D-16)", async () => {
    writesEnabled = false;
    tokens = [token({ name: "ci" }), token({ id: "u".repeat(32), name: "dash", mode: "write" })];
    renderDialog();
    const d = await dialog();
    await within(d).findByText("dash");
    const dash = rotateBtn(d, "dash");
    expect(dash.disabled).toBe(true);
    expect(document.getElementById(dash.getAttribute("aria-describedby") ?? "")?.textContent).toBe(
      WRITES_OFF_MARKER,
    );
    expect(rotateBtn(d, "ci").disabled).toBe(false);
    expect(revokeBtn(d, "dash").disabled).toBe(false);
  });

  it("keeps Rotate enabled for an expired token (D-10)", async () => {
    tokens = [token({ name: "old", expired: true, expiresAt: "2026-01-01T00:00:00Z" })];
    renderDialog();
    const d = await dialog();
    await within(d).findByText("old");
    expect(rotateBtn(d, "old").disabled).toBe(false);
  });

  it("disables Rotate and Revoke on every row while a revoke is open (one request at a time)", async () => {
    tokens = [token({ name: "ci" }), token({ id: "u".repeat(32), name: "dash" })];
    renderDialog();
    const d = await dialog();
    await within(d).findByText("ci");
    fireEvent.click(revokeBtn(d, "ci"));
    await screen.findByRole("alertdialog");
    const hidden = (name: string) =>
      within(d).getByRole("button", { name, hidden: true }) as HTMLButtonElement;
    for (const name of ["Rotate, ci", "Rotate, dash", "Revoke, ci", "Revoke, dash"]) {
      expect(hidden(name).disabled).toBe(true);
    }
  });

  it("offers no Rotate or Revoke while the list loads (UC-41-02)", async () => {
    let release = () => {};
    listGate = new Promise<void>((resolve) => {
      release = resolve;
    });
    renderDialog();
    const d = await dialog();
    expect(within(d).queryByRole("button", { name: /^Rotate/ })).toBeNull();
    expect(within(d).queryByRole("button", { name: /^Revoke/ })).toBeNull();
    release();
    await within(d).findByText("Homepage");
    expect(rotateBtn(d, "Homepage").disabled).toBe(false);
  });

  it("offers no Rotate when the list failed to load (UC-41-03)", async () => {
    listStatus = 500;
    renderDialog();
    const d = await dialog();
    expect(await within(d).findByText("Couldn't load your tokens.")).toBeTruthy();
    expect(within(d).queryByRole("button", { name: /^Rotate/ })).toBeNull();
  });

  it("keeps Esc, an outside click and Discard draft inert while a rotation is pending (UC-41-23)", async () => {
    const answer = holdRotate();
    const onOpenChange = vi.fn();
    tokens = [token({ name: "ci" })];
    renderDialog(onOpenChange);
    const d = await dialog();
    await within(d).findByText("ci");
    fireEvent.click(rotateBtn(d, "ci"));
    fireEvent.click(await within(d).findByRole("button", { name: "Rotate token" }));
    await within(d).findByRole("button", { name: /Rotating/ });

    fireEvent.keyDown(d, { key: "Escape" });
    fireEvent.pointerDown(document.body);
    fireEvent.click(within(d).getByRole("button", { name: "Discard draft" }));
    expect(onOpenChange).not.toHaveBeenCalled();
    expect(screen.getByRole("dialog", { name: "Rotate ci" })).toBeTruthy();
    expect(within(d).getByRole("button", { name: /Rotating/ })).toBeTruthy();

    answer(Response.json({ token: token({ name: "ci" }), secret: SECRET }));
    expect(await within(d).findByText("Token rotated")).toBeTruthy();
  });

  it("keeps Esc and an outside click inert on the rotated panel (T-41-59)", async () => {
    const onOpenChange = vi.fn();
    tokens = [token({ name: "ci" })];
    renderDialog(onOpenChange);
    const d = await dialog();
    await within(d).findByText("ci");
    fireEvent.click(rotateBtn(d, "ci"));
    fireEvent.click(await within(d).findByRole("button", { name: "Rotate token" }));
    await within(d).findByText("Token rotated");
    fireEvent.keyDown(d, { key: "Escape" });
    fireEvent.pointerDown(document.body);
    expect(onOpenChange).not.toHaveBeenCalled();
    expect(within(d).getByText(SECRET)).toBeTruthy();
  });

  it("closes from the rotated panel to the list with no secret, and a reopen shows none (T-41-59)", async () => {
    tokens = [token({ name: "ci" })];
    function Harness() {
      const [open, setOpen] = useState(true);
      return (
        <QueryClientProvider client={queryClient}>
          <TooltipProvider>
            <button type="button" onClick={() => setOpen(true)}>
              Open tokens
            </button>
            <TokensDialog open={open} onOpenChange={setOpen} />
          </TooltipProvider>
        </QueryClientProvider>
      );
    }
    render(<Harness />);
    const d = await dialog();
    await within(d).findByText("ci");
    fireEvent.click(rotateBtn(d, "ci"));
    fireEvent.click(await within(d).findByRole("button", { name: "Rotate token" }));
    await within(d).findByText(SECRET);
    fireEvent.click(within(d).getByRole("button", { name: "Done" }));
    await within(d).findByRole("button", { name: "Close" });
    expect(screen.queryByText(SECRET)).toBeNull();

    fireEvent.click(within(d).getByRole("button", { name: "Close" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    fireEvent.click(screen.getByRole("button", { name: "Open tokens" }));
    const again = await dialog();
    await within(again).findByText("ci");
    expect(screen.queryByText(SECRET)).toBeNull();
    expect(screen.queryByText("Token rotated")).toBeNull();
    expect(screen.queryByText("Rotate ci")).toBeNull();
  });

  it("discards the draft back to the list with focus on that row's Rotate, and a reopened view has the defaults", async () => {
    const d = await openRotate();
    fireEvent.click(within(d).getByRole("radio", { name: /Stop the old secret now/ }));
    expect(
      within(d)
        .getByRole("radio", { name: /Stop the old secret now/ })
        .getAttribute("aria-checked"),
    ).toBe("true");

    fireEvent.click(within(d).getByRole("button", { name: "Discard draft" }));
    const button = await within(d).findByRole("button", { name: "Rotate, ci" });
    await waitFor(() => expect(document.activeElement).toBe(button));
    expect(calls.filter((c) => c.startsWith("POST"))).toEqual([]);

    fireEvent.click(button);
    await within(d).findByRole("button", { name: "Rotate token" });
    expect(
      within(d)
        .getByRole("radio", { name: /Keep the old secret working for 1 hour/ })
        .getAttribute("aria-checked"),
    ).toBe("true");
  });

  it.each([
    ["404", () => problem(404, "not_found"), "That token is gone. It may have been revoked."],
    [
      "409 api_writes_disabled",
      () => problem(409, "api_writes_disabled"),
      "Write tokens are turned off, so a token that can write can't be rotated now.",
    ],
    [
      "409 api_tokens_disabled",
      () => problem(409, "api_tokens_disabled"),
      "API tokens are turned off, so a token can't be rotated now.",
    ],
    [
      "409 name taken",
      () => problem(409, "token_name_taken"),
      "Another token already has this name. Revoke one of them, then try again.",
    ],
  ])("reads the list again when a rotation answers %s (UC-41-24)", async (_label, answer, text) => {
    const d = await openRotate();
    rotate = answer;
    const before = calls.filter((c) => c === "GET /api/me/tokens").length;
    fireEvent.click(within(d).getByRole("button", { name: "Rotate token" }));
    expect(await within(d).findByText(text)).toBeTruthy();
    await waitFor(() =>
      expect(calls.filter((c) => c === "GET /api/me/tokens").length).toBeGreaterThan(before),
    );
  });

  it("after a 404 the row is gone once discarded, and focus goes to Create token (UC-41-24)", async () => {
    const d = await openRotate();
    rotate = () => {
      tokens = [];
      return problem(404, "not_found");
    };
    fireEvent.click(within(d).getByRole("button", { name: "Rotate token" }));
    await within(d).findByText("That token is gone. It may have been revoked.");

    fireEvent.click(within(d).getByRole("button", { name: "Discard draft" }));
    expect(await within(d).findByText("No API tokens")).toBeTruthy();
    expect(within(d).queryByRole("button", { name: /^Rotate/ })).toBeNull();
    await waitFor(() => expect(document.activeElement).toBe(createButton(d)));
  });
});

describe("revoked rows in the list (D-10, AM-01)", () => {
  const REVOKED_AT = new Date(Date.now() - 2 * 3_600_000).toISOString();
  const NOTE = "Revoked tokens stay listed for 90 days, then are removed.";
  const revoked = (over: Record<string, unknown> = {}) =>
    token({
      id: "r".repeat(32),
      name: "Cut off",
      revokedAt: REVOKED_AT,
      revokedBy: "ada",
      ...over,
    });
  const problem = (status: number, type: string, detail = "") =>
    Response.json({ status, type, title: type, detail }, { status });

  it("shows the table, the marker and the note for a list of only revoked rows, and keeps Create token (UC-44-17)", async () => {
    tokens = [revoked()];
    renderDialog();
    const d = await dialog();
    expect(await within(d).findByText("Revoked by ada, 2 h ago")).toBeTruthy();
    expect(
      within(d).queryByText("No API tokens", { selector: "[data-slot=empty-title]" }),
    ).toBeNull();
    expect(within(d).getByRole("table")).toBeTruthy();
    expect(within(d).getByText(NOTE)).toBeTruthy();
    expect(createButton(d).disabled).toBe(false);
    // Nothing to do on the row.
    const row = within(d).getByText("Cut off").closest("tr") as HTMLElement;
    expect(within(row).queryAllByRole("button")).toHaveLength(0);
  });

  it("lists live rows first and shows the note only while a revoked row shows (UC-44-20, UC-44-23)", async () => {
    tokens = [token({ name: "ci" }), revoked()];
    renderDialog();
    const d = await dialog();
    await within(d).findByText("ci");
    const rows = within(d).getAllByRole("row").slice(1);
    expect(rows.map((r) => r.querySelector("td")?.textContent)).toEqual([
      expect.stringContaining("ci"),
      expect.stringContaining("Cut off"),
    ]);
    expect(within(d).getByText(NOTE)).toBeTruthy();
    cleanup();
    queryClient.clear();

    tokens = [token({ name: "ci" })];
    renderDialog();
    const d2 = await dialog();
    await within(d2).findByText("ci");
    expect(within(d2).queryByText(NOTE)).toBeNull();
  });

  it("shows no note while the list loads or after a failed load (UC-44-18, UC-44-19)", async () => {
    tokens = [revoked()];
    let release = () => {};
    listGate = new Promise<void>((resolve) => {
      release = resolve;
    });
    renderDialog();
    const d = await dialog();
    expect(within(d).getByRole("table").getAttribute("aria-busy")).toBe("true");
    expect(within(d).queryByText(NOTE)).toBeNull();
    release();
    await within(d).findByText("Cut off");
    cleanup();
    queryClient.clear();

    listGate = null;
    listStatus = 500;
    renderDialog();
    const d2 = await dialog();
    expect(await within(d2).findByText("Couldn't load your tokens.")).toBeTruthy();
    expect(within(d2).queryByText(NOTE)).toBeNull();
  });

  it("returns focus to the rotated row's Rotate button with a revoked row in the list", async () => {
    tokens = [token({ name: "ci" }), revoked()];
    renderDialog();
    const d = await dialog();
    await within(d).findByText("ci");
    expect(within(d).getAllByRole("button", { name: /^Rotate/ })).toHaveLength(1);

    fireEvent.click(within(d).getByRole("button", { name: "Rotate, ci" }));
    fireEvent.click(await within(d).findByRole("button", { name: "Rotate token" }));
    await within(d).findByText("Token rotated");
    fireEvent.click(within(d).getByRole("button", { name: "Done" }));
    const button = await within(d).findByRole("button", { name: "Rotate, ci" });
    await waitFor(() => expect(document.activeElement).toBe(button));
  });

  it("returns focus to Create token after a revoke, with the revoked row still listed", async () => {
    tokens = [token({ name: "ci" }), revoked()];
    renderDialog();
    const d = await dialog();
    await within(d).findByText("ci");
    fireEvent.click(within(d).getByRole("button", { name: "Revoke, ci" }));
    const confirm = await screen.findByRole("alertdialog", { name: "Revoke ci?" });
    fireEvent.click(within(confirm).getByRole("button", { name: "Revoke token" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    await waitFor(() => expect(within(d).queryByText("ci")).toBeNull());
    await waitFor(() => expect(document.activeElement).toBe(createButton(d)));
    expect(within(d).getByText("Cut off")).toBeTruthy();
  });

  it("names the number the server gave when a create is refused at the cap, whatever rows are listed", async () => {
    tokens = [token({ name: "ci" }), revoked(), revoked({ id: "s".repeat(32), name: "Cut off 2" })];
    create = () => problem(409, "token_limit", "You have 50 tokens. Revoke one.");
    renderDialog();
    const d = await dialog();
    await within(d).findByText("ci");
    fireEvent.click(createButton(d));
    const form = await screen.findByRole("dialog", { name: "Create an API token" });
    fireEvent.change(within(form).getByLabelText("Name"), { target: { value: "Homepage" } });
    fireEvent.click(within(form).getByRole("button", { name: "Create token" }));
    const alert = await within(form).findByRole("alert");
    expect(alert.textContent).toBe(
      "You have 50 tokens. Revoke one you no longer use, then try again.",
    );
  });
});

// The bell holds the token warnings query for as long as the app is open. Whatever fixes a token
// in this dialog makes it read again at once, so an item whose cause is gone does not wait for the
// next poll (D-13). Nothing is removed by the browser itself: it only asks again.
describe("the bell's token warnings after a change here (D-13)", () => {
  async function observeWarnings() {
    function Observer() {
      useQuery({
        queryKey: TOKEN_WARNINGS_KEY,
        queryFn: async () => {
          const { data } = await api.GET("/api/me/warnings");
          return data?.items ?? [];
        },
      });
      return null;
    }
    render(
      <QueryClientProvider client={queryClient}>
        <Observer />
      </QueryClientProvider>,
    );
    await waitFor(() => expect(warningReads).toBe(1));
  }

  it("reads them again after a revoke", async () => {
    await observeWarnings();
    renderDialog();
    const d = await dialog();
    await within(d).findByText("Homepage");
    fireEvent.click(within(d).getByRole("button", { name: "Revoke, Homepage" }));
    const confirm = await screen.findByRole("alertdialog", { name: "Revoke Homepage?" });
    fireEvent.click(within(confirm).getByRole("button", { name: "Revoke token" }));
    await waitFor(() => expect(warningReads).toBe(2));
  });

  it("reads them again after a rotate", async () => {
    await observeWarnings();
    renderDialog();
    const d = await dialog();
    await within(d).findByText("Homepage");
    fireEvent.click(within(d).getByRole("button", { name: "Rotate, Homepage" }));
    fireEvent.click(await within(d).findByRole("button", { name: "Rotate token" }));
    expect(await within(d).findByText("Token rotated")).toBeTruthy();
    await waitFor(() => expect(warningReads).toBe(2));
  });

  it("reads them again after a create", async () => {
    create = () => {
      const made = token({ id: "n".repeat(32), name: "pipeline" });
      tokens = [made, ...tokens];
      return Response.json({ token: made, secret: SECRET }, { status: 201 });
    };
    await observeWarnings();
    renderDialog();
    const d = await dialog();
    await within(d).findByText("Homepage");
    fireEvent.click(createButton(d));
    const form = await screen.findByRole("dialog", { name: "Create an API token" });
    fireEvent.change(within(form).getByLabelText("Name"), { target: { value: "pipeline" } });
    fireEvent.click(within(form).getByRole("button", { name: "Create token" }));
    await screen.findByRole("dialog", { name: "Token created" });
    await waitFor(() => expect(warningReads).toBe(2));
  });

  it("does not read them again when a revoke is cancelled", async () => {
    await observeWarnings();
    renderDialog();
    const d = await dialog();
    await within(d).findByText("Homepage");
    fireEvent.click(within(d).getByRole("button", { name: "Revoke, Homepage" }));
    const confirm = await screen.findByRole("alertdialog", { name: "Revoke Homepage?" });
    fireEvent.click(within(confirm).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(calls.filter((c) => c.startsWith("DELETE"))).toEqual([]);
    expect(warningReads).toBe(1);
  });
});
