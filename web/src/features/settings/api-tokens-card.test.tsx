// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import type { APITokenSettings, APITokenWriteSettings } from "@/api/tokens";
import { ApiTokensCard } from "@/features/settings/api-tokens-card";
import "@/i18n";
import { makeMe } from "@/test-me";

// The "API tokens" card on Settings > General (plan 40-14, D-11, D-17, AM-01).

const toastSuccess = vi.hoisted(() => vi.fn());
vi.mock("@/lib/toast", () => ({ toastSuccess, toastError: vi.fn() }));

interface Sent {
  method: string;
  path: string;
  body?: unknown;
}
let sent: Sent[];
let held: APITokenSettings;
let heldWrites: APITokenWriteSettings;
let me: ReturnType<typeof makeMe>;
let getAnswer: () => Response | Promise<Response>;
let putAnswer: (body: { enabled: boolean }) => Response | Promise<Response>;
let getWritesAnswer: () => Response | Promise<Response>;
let putWritesAnswer: (body: { enabled: boolean }) => Response | Promise<Response>;

beforeEach(() => {
  sent = [];
  held = { enabled: false, storedEnabled: false, locked: false };
  heldWrites = { enabled: true, storedEnabled: true, locked: false };
  me = makeMe({ instanceAdmin: true });
  getAnswer = () => Response.json(held);
  putAnswer = (body) => {
    held = { ...held, enabled: body.enabled, storedEnabled: body.enabled };
    return Response.json(held);
  };
  getWritesAnswer = () => Response.json(heldWrites);
  putWritesAnswer = (body) => {
    heldWrites = { ...heldWrites, enabled: body.enabled, storedEnabled: body.enabled };
    return Response.json(heldWrites);
  };
  toastSuccess.mockClear();
  setCsrfToken(null);
  queryClient.setDefaultOptions({ queries: { retry: false, refetchOnWindowFocus: false } });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const url = new URL(req.url);
      const body =
        req.method === "PUT"
          ? await req
              .clone()
              .json()
              .catch(() => undefined)
          : undefined;
      sent.push({ method: req.method, path: url.pathname, body });
      if (url.pathname === "/api/me") return Response.json(me);
      if (url.pathname === "/api/settings/api-tokens") {
        return req.method === "PUT" ? putAnswer(body as { enabled: boolean }) : getAnswer();
      }
      if (url.pathname === "/api/settings/api-token-writes") {
        return req.method === "PUT"
          ? putWritesAnswer(body as { enabled: boolean })
          : getWritesAnswer();
      }
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  queryClient.clear();
});

// The card draws a Link to the tokens tab, so it needs a router above it: the card's own page and
// the tab it links to.
function renderCard() {
  const root = createRootRoute();
  const router = createRouter({
    routeTree: root.addChildren([
      createRoute({ getParentRoute: () => root, path: "/", component: ApiTokensCard }),
      createRoute({ getParentRoute: () => root, path: "/settings/access/tokens" }),
    ]),
    history: createMemoryHistory({ initialEntries: ["/"] }),
  });
  return render(
    <QueryClientProvider client={queryClient}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
}

const puts = () => sent.filter((s) => s.method === "PUT");

async function loaded() {
  // The loading card has its own disabled switch: wait for the setting itself.
  await screen.findByText(/^On by default\. When off, every token is refused/);
  await waitFor(() => expect(queryClient.getQueryData(["me"])).toBeTruthy());
  await act(async () => {});
  return screen.getByRole("switch", { name: "Allow API tokens" });
}

const save = () => screen.getByRole("button", { name: "Save API token setting" });

// The write tokens section: its switch and Save button, once its own setting has loaded.
async function writesLoaded() {
  await screen.findByText(/^On by default\. When off, tokens that can write/);
  await waitFor(() => expect(queryClient.getQueryData(["me"])).toBeTruthy());
  await act(async () => {});
  return screen.getByRole("switch", { name: "Allow write tokens" });
}

const saveWrites = () => screen.getByRole("button", { name: "Save write token setting" });
const writePuts = () => puts().filter((s) => s.path === "/api/settings/api-token-writes");
const tokenPuts = () => puts().filter((s) => s.path === "/api/settings/api-tokens");

describe("ApiTokensCard", () => {
  it("turns tokens on and saves", async () => {
    renderCard();
    const toggle = await loaded();
    expect(toggle.getAttribute("aria-checked")).toBe("false");
    expect(document.getElementById("api-tokens")).not.toBeNull();

    fireEvent.click(toggle);
    expect(screen.getByText("Saving turns API tokens on.")).toBeTruthy();
    fireEvent.click(save());

    await waitFor(() => expect(puts()).toHaveLength(1));
    expect(puts()[0]?.body).toEqual({ enabled: true });
    await waitFor(() => expect(toastSuccess).toHaveBeenCalledWith("API tokens turned on."));
    await waitFor(() =>
      expect(
        screen.getByRole("switch", { name: "Allow API tokens" }).getAttribute("aria-checked"),
      ).toBe("true"),
    );
  });

  it("shows a disabled switch, its label and a status text while loading (UC-22)", async () => {
    getAnswer = () => new Promise<Response>(() => {});
    renderCard();
    // The write section has its own query: wait until it has answered, so the one status text
    // and the two skeleton lines are the API tokens section's.
    await screen.findByText(/^On by default\. When off, tokens that can write/);
    const toggle = await screen.findByRole("switch", { name: "Allow API tokens" });
    expect((toggle as HTMLButtonElement).disabled).toBe(true);
    expect(screen.getByRole("status").textContent).toBe("Loading this setting");
    expect(document.querySelectorAll('[data-slot="skeleton"]')).toHaveLength(2);
    expect(screen.queryByRole("button", { name: "Save API token setting" })).toBeNull();
  });

  it("shows a load failure with Try again, which reads it again (UC-23)", async () => {
    getAnswer = () => Response.json({}, { status: 500 });
    renderCard();
    expect(await screen.findByText("Couldn't load this setting.")).toBeTruthy();
    getAnswer = () => Response.json(held);
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByRole("switch", { name: "Allow API tokens" })).toBeTruthy();
    expect(screen.queryByText("Couldn't load this setting.")).toBeNull();
  });

  it("keeps the draft and shows an alert when the save fails (UC-23)", async () => {
    putAnswer = () => Response.json({}, { status: 500 });
    renderCard();
    const toggle = await loaded();
    fireEvent.click(toggle);
    fireEvent.click(save());
    expect((await screen.findByRole("alert")).textContent).toContain(
      "Something went wrong. Try again.",
    );
    expect(toastSuccess).not.toHaveBeenCalled();
    expect(
      screen.getByRole("switch", { name: "Allow API tokens" }).getAttribute("aria-checked"),
    ).toBe("true");
    expect(save().getAttribute("aria-disabled")).toBe("false");
  });

  it("tells an unreachable server apart from a refusal (UC-23)", async () => {
    renderCard();
    const toggle = await loaded();
    putAnswer = () => {
      throw new TypeError("network down");
    };
    fireEvent.click(toggle);
    fireEvent.click(save());
    expect((await screen.findByRole("alert")).textContent).toBe(
      "Can't reach TierPlan. Check your connection and try again.",
    );
  });

  it("drops the draft and redraws locked, with no error, on 409 api_tokens_locked (UC-23, AM-01)", async () => {
    putAnswer = () => {
      held = { enabled: false, storedEnabled: false, locked: true, lockVar: "TIERPLAN_API_TOKENS" };
      return new Response(
        JSON.stringify({ status: 409, type: "api_tokens_locked", title: "Conflict" }),
        { status: 409, headers: { "Content-Type": "application/problem+json" } },
      );
    };
    renderCard();
    const toggle = await loaded();
    fireEvent.click(toggle);
    fireEvent.click(save());
    await waitFor(() =>
      expect(screen.getByText(/Set by the/).textContent).toContain("TIERPLAN_API_TOKENS"),
    );
    expect(screen.queryByRole("alert")).toBeNull();
    expect(toastSuccess).not.toHaveBeenCalled();
    const locked = screen.getByRole("switch", { name: "Allow API tokens" });
    expect((locked as HTMLButtonElement).disabled).toBe(true);
    expect(locked.getAttribute("aria-checked")).toBe("false");
    expect(screen.queryByRole("button", { name: "Save API token setting" })).toBeNull();
  });

  it("keeps Save aria-disabled until the draft differs and sends nothing before (UC-24)", async () => {
    renderCard();
    const toggle = await loaded();
    expect(save().getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(save());
    expect(puts()).toHaveLength(0);
    fireEvent.click(toggle);
    expect(save().getAttribute("aria-disabled")).toBe("false");
    fireEvent.click(toggle);
    expect(save().getAttribute("aria-disabled")).toBe("true");
    expect(screen.queryByText(/Saving turns API tokens/)).toBeNull();
  });

  it("asks before turning tokens off, with Cancel focused (UC-24, T-40-37)", async () => {
    held = { enabled: true, storedEnabled: true, locked: false };
    renderCard();
    const toggle = await loaded();
    expect(toggle.getAttribute("aria-checked")).toBe("true");
    fireEvent.click(toggle);
    expect(screen.getByText("Saving turns API tokens off.")).toBeTruthy();
    fireEvent.click(save());

    const dialog = await screen.findByRole("alertdialog", { name: "Turn off API tokens?" });
    expect(dialog.textContent).toContain("Every token stops working at once");
    expect(puts()).toHaveLength(0);
    await waitFor(() =>
      expect(document.activeElement).toBe(screen.getByRole("button", { name: "Cancel" })),
    );

    fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(puts()).toHaveLength(0);
    expect(
      screen.getByRole("switch", { name: "Allow API tokens" }).getAttribute("aria-checked"),
    ).toBe("true");
    expect(save().getAttribute("aria-disabled")).toBe("true");
  });

  it("turns tokens off after the confirmation (UC-24)", async () => {
    held = { enabled: true, storedEnabled: true, locked: false };
    renderCard();
    const toggle = await loaded();
    fireEvent.click(toggle);
    fireEvent.click(save());
    fireEvent.click(await screen.findByRole("button", { name: "Turn off API tokens" }));

    await waitFor(() => expect(puts()).toHaveLength(1));
    expect(puts()[0]?.body).toEqual({ enabled: false });
    await waitFor(() => expect(toastSuccess).toHaveBeenCalledWith("API tokens turned off."));
    await waitFor(() =>
      expect(
        screen.getByRole("switch", { name: "Allow API tokens" }).getAttribute("aria-checked"),
      ).toBe("false"),
    );
    expect(screen.queryByRole("alertdialog")).toBeNull();
  });

  it("keeps the switch Off while the turn-off save is pending (WR-05)", async () => {
    held = { enabled: true, storedEnabled: true, locked: false };
    let release: (r: Response) => void = () => {};
    putAnswer = () => new Promise<Response>((resolve) => (release = resolve));
    renderCard();
    const toggle = await loaded();
    fireEvent.click(toggle);
    fireEvent.click(save());
    fireEvent.click(await screen.findByRole("button", { name: "Turn off API tokens" }));

    await waitFor(() => expect(puts()).toHaveLength(1));
    expect(
      screen.getByRole("switch", { name: "Allow API tokens" }).getAttribute("aria-checked"),
    ).toBe("false");

    held = { enabled: false, storedEnabled: false, locked: false };
    await act(async () => release(Response.json(held)));
    await waitFor(() => expect(toastSuccess).toHaveBeenCalledWith("API tokens turned off."));
    expect(
      screen.getByRole("switch", { name: "Allow API tokens" }).getAttribute("aria-checked"),
    ).toBe("false");
  });

  it("keeps the switch Off, with the error and Save enabled, when the turn-off save fails (WR-05)", async () => {
    held = { enabled: true, storedEnabled: true, locked: false };
    putAnswer = () => Response.json({}, { status: 500 });
    renderCard();
    const toggle = await loaded();
    fireEvent.click(toggle);
    fireEvent.click(save());
    fireEvent.click(await screen.findByRole("button", { name: "Turn off API tokens" }));

    expect((await screen.findByRole("alert")).textContent).toContain(
      "Something went wrong. Try again.",
    );
    expect(
      screen.getByRole("switch", { name: "Allow API tokens" }).getAttribute("aria-checked"),
    ).toBe("false");
    expect(save().getAttribute("aria-disabled")).toBe("false");
    expect(toastSuccess).not.toHaveBeenCalled();
  });

  it("is read-only without settings.write (UC-25)", async () => {
    me = makeMe({ permissions: { global: ["settings.read"], environments: {} } });
    renderCard();
    const toggle = await loaded();
    await waitFor(() =>
      expect(screen.getByText("You can view these settings but not change them.")).toBeTruthy(),
    );
    expect((toggle as HTMLButtonElement).disabled).toBe(true);
    expect(screen.queryByRole("button", { name: "Save API token setting" })).toBeNull();
    fireEvent.click(toggle);
    expect(puts()).toHaveLength(0);
  });

  it("shows the lock from the API's variable and sends no write (UC-25, AM-01)", async () => {
    held = { enabled: true, storedEnabled: false, locked: true, lockVar: "TIERPLAN_API_TOKENS" };
    renderCard();
    const toggle = await loaded();
    expect((toggle as HTMLButtonElement).disabled).toBe(true);
    expect(toggle.getAttribute("aria-checked")).toBe("true");
    expect(screen.getByText(/Set by the/).textContent).toBe(
      "Set by the TIERPLAN_API_TOKENS environment variable.",
    );
    expect(screen.getByText(/Stored value:/).textContent).toBe(
      "Stored value: off, used if TIERPLAN_API_TOKENS is removed.",
    );
    expect(screen.queryByRole("button", { name: "Save API token setting" })).toBeNull();
    fireEvent.click(toggle);
    expect(puts()).toHaveLength(0);
    expect(sent.filter((s) => s.path === "/api/settings/api-tokens")).toHaveLength(1);
  });

  it("writes the variable name from the response, not from the component (prohibition)", async () => {
    held = { enabled: false, storedEnabled: true, locked: true, lockVar: "TIERPLAN_OTHER_SWITCH" };
    renderCard();
    await loaded();
    expect(screen.getByText(/Set by the/).textContent).toBe(
      "Set by the TIERPLAN_OTHER_SWITCH environment variable.",
    );
    expect(screen.getByText(/Stored value:/).textContent).toBe(
      "Stored value: on, used if TIERPLAN_OTHER_SWITCH is removed.",
    );
    expect(document.body.textContent).not.toContain("TIERPLAN_API_TOKENS");
  });

  it("keeps the touch sizes under 768px and has two switches (UC-26, UC-27)", async () => {
    renderCard();
    const toggle = await loaded();
    const writes = await writesLoaded();
    expect(save().className).toContain("max-md:w-full");
    expect(toggle.parentElement?.className).toContain("max-md:min-h-11");
    expect(saveWrites().className).toContain("max-md:w-full");
    expect(writes.parentElement?.className).toContain("max-md:min-h-11");
    expect(saveWrites().className).toContain("h-11");
    expect(screen.getAllByRole("switch")).toHaveLength(2);
    expect(screen.queryByRole("list")).toBeNull();
    expect(screen.queryByRole("table")).toBeNull();
  });

  it("turns write tokens off after the confirmation (D-14)", async () => {
    renderCard();
    const toggle = await writesLoaded();
    expect(toggle.getAttribute("aria-checked")).toBe("true");
    fireEvent.click(toggle);
    expect(screen.getByText("Saving turns write tokens off.")).toBeTruthy();
    fireEvent.click(saveWrites());

    const dialog = await screen.findByRole("alertdialog", { name: "Turn off write tokens?" });
    expect(dialog.textContent).toContain("Tokens that can write act as read-only at once.");
    expect(writePuts()).toHaveLength(0);
    await waitFor(() =>
      expect(document.activeElement).toBe(
        screen.getByRole("button", { name: "Keep write tokens on" }),
      ),
    );

    fireEvent.click(screen.getByRole("button", { name: "Turn off write tokens" }));
    await waitFor(() => expect(writePuts()).toHaveLength(1));
    expect(writePuts()[0]?.body).toEqual({ enabled: false });
    await waitFor(() => expect(toastSuccess).toHaveBeenCalledWith("Write tokens turned off."));
    await waitFor(() =>
      expect(
        screen.getByRole("switch", { name: "Allow write tokens" }).getAttribute("aria-checked"),
      ).toBe("false"),
    );
    expect(tokenPuts()).toHaveLength(0);
  });

  it("turns write tokens on with no dialog and toasts (D-14)", async () => {
    heldWrites = { enabled: false, storedEnabled: false, locked: false };
    renderCard();
    const toggle = await writesLoaded();
    expect(toggle.getAttribute("aria-checked")).toBe("false");
    fireEvent.click(toggle);
    expect(screen.getByText("Saving turns write tokens on.")).toBeTruthy();
    fireEvent.click(saveWrites());
    await waitFor(() => expect(writePuts()).toHaveLength(1));
    expect(writePuts()[0]?.body).toEqual({ enabled: true });
    expect(screen.queryByRole("alertdialog")).toBeNull();
    await waitFor(() => expect(toastSuccess).toHaveBeenCalledWith("Write tokens turned on."));
    expect(tokenPuts()).toHaveLength(0);
  });

  it("keeps Keep write tokens on as a way back: nothing is sent and the switch returns (D-14)", async () => {
    renderCard();
    const toggle = await writesLoaded();
    fireEvent.click(toggle);
    fireEvent.click(saveWrites());
    fireEvent.click(await screen.findByRole("button", { name: "Keep write tokens on" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(writePuts()).toHaveLength(0);
    expect(
      screen.getByRole("switch", { name: "Allow write tokens" }).getAttribute("aria-checked"),
    ).toBe("true");
    expect(saveWrites().getAttribute("aria-disabled")).toBe("true");
  });

  it("names each section as a group by its switch label (D-14)", async () => {
    renderCard();
    await loaded();
    await writesLoaded();
    expect(screen.getByRole("group", { name: "Allow API tokens" })).toBeTruthy();
    expect(screen.getByRole("group", { name: "Allow write tokens" })).toBeTruthy();
  });

  it("shows its own disabled switch and status while the tokens section is already usable (UC-41-30)", async () => {
    getWritesAnswer = () => new Promise<Response>(() => {});
    renderCard();
    const toggle = await loaded();
    expect((toggle as HTMLButtonElement).disabled).toBe(false);
    const writes = screen.getByRole("switch", { name: "Allow write tokens" });
    expect((writes as HTMLButtonElement).disabled).toBe(true);
    expect(screen.getByRole("status").textContent).toBe("Loading this setting");
    expect(screen.queryByRole("button", { name: "Save write token setting" })).toBeNull();
    // Saving the tokens switch is not held back by the writes query.
    fireEvent.click(toggle);
    expect(save().getAttribute("aria-disabled")).toBe("false");
  });

  it("holds the tokens section back from nothing when the writes query fails, and Try again reads it again (UC-41-31)", async () => {
    getWritesAnswer = () => Response.json({}, { status: 500 });
    renderCard();
    const toggle = await loaded();
    expect(await screen.findByText("Couldn't load this setting.")).toBeTruthy();
    expect((toggle as HTMLButtonElement).disabled).toBe(false);
    expect(screen.getAllByRole("button", { name: "Try again" })).toHaveLength(1);
    expect(screen.queryByRole("switch", { name: "Allow write tokens" })).toBeNull();
    const before = sent.filter((s) => s.path === "/api/settings/api-token-writes").length;
    getWritesAnswer = () => Response.json(heldWrites);
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByRole("switch", { name: "Allow write tokens" })).toBeTruthy();
    expect(sent.filter((s) => s.path === "/api/settings/api-token-writes").length).toBe(before + 1);
    expect(screen.queryByText("Couldn't load this setting.")).toBeNull();
  });

  it("keeps the draft and shows an alert above Save when the write save fails (UC-41-31)", async () => {
    heldWrites = { enabled: false, storedEnabled: false, locked: false };
    putWritesAnswer = () => Response.json({}, { status: 500 });
    renderCard();
    const toggle = await writesLoaded();
    fireEvent.click(toggle);
    fireEvent.click(saveWrites());
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toContain("Something went wrong. Try again.");
    expect(
      alert.compareDocumentPosition(saveWrites()) & Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
    expect(toastSuccess).not.toHaveBeenCalled();
    expect(
      screen.getByRole("switch", { name: "Allow write tokens" }).getAttribute("aria-checked"),
    ).toBe("true");
    expect(saveWrites().getAttribute("aria-disabled")).toBe("false");
  });

  it("tells an unreachable server apart from a refusal on the write save (UC-41-31)", async () => {
    heldWrites = { enabled: false, storedEnabled: false, locked: false };
    renderCard();
    const toggle = await writesLoaded();
    putWritesAnswer = () => {
      throw new TypeError("network down");
    };
    fireEvent.click(toggle);
    fireEvent.click(saveWrites());
    expect((await screen.findByRole("alert")).textContent).toBe(
      "Can't reach TierPlan. Check your connection and try again.",
    );
  });

  it("drops the draft and redraws locked, with no error, on 409 api_token_writes_locked (UC-41-31)", async () => {
    putWritesAnswer = () => {
      heldWrites = {
        enabled: true,
        storedEnabled: true,
        locked: true,
        lockVar: "TIERPLAN_API_TOKEN_WRITES",
      };
      return new Response(
        JSON.stringify({ status: 409, type: "api_token_writes_locked", title: "Conflict" }),
        { status: 409, headers: { "Content-Type": "application/problem+json" } },
      );
    };
    renderCard();
    const toggle = await writesLoaded();
    fireEvent.click(toggle);
    fireEvent.click(saveWrites());
    fireEvent.click(await screen.findByRole("button", { name: "Turn off write tokens" }));
    await waitFor(() =>
      expect(screen.getByText(/Set by the/).textContent).toContain("TIERPLAN_API_TOKEN_WRITES"),
    );
    expect(screen.queryByRole("alert")).toBeNull();
    expect(toastSuccess).not.toHaveBeenCalled();
    const locked = screen.getByRole("switch", { name: "Allow write tokens" });
    expect((locked as HTMLButtonElement).disabled).toBe(true);
    expect(locked.getAttribute("aria-checked")).toBe("true");
    expect(screen.queryByRole("button", { name: "Save write token setting" })).toBeNull();
  });

  it("shows the write lock from the API's variable and sends no write (lock)", async () => {
    heldWrites = {
      enabled: false,
      storedEnabled: true,
      locked: true,
      lockVar: "TIERPLAN_API_TOKEN_WRITES",
    };
    renderCard();
    const toggle = await writesLoaded();
    expect((toggle as HTMLButtonElement).disabled).toBe(true);
    expect(toggle.getAttribute("aria-checked")).toBe("false");
    expect(screen.getByText(/Set by the/).textContent).toBe(
      "Set by the TIERPLAN_API_TOKEN_WRITES environment variable.",
    );
    expect(screen.getByText(/Stored value:/).textContent).toBe(
      "Stored value: on, used if TIERPLAN_API_TOKEN_WRITES is removed.",
    );
    expect(screen.queryByRole("button", { name: "Save write token setting" })).toBeNull();
    fireEvent.click(toggle);
    expect(writePuts()).toHaveLength(0);
    // The API tokens section is not locked by it.
    expect(
      (screen.getByRole("switch", { name: "Allow API tokens" }) as HTMLButtonElement).disabled,
    ).toBe(false);
  });

  it("writes the write lock's variable name from the response, not from the component (prohibition)", async () => {
    heldWrites = {
      enabled: true,
      storedEnabled: false,
      locked: true,
      lockVar: "TIERPLAN_OTHER_WRITES",
    };
    renderCard();
    await writesLoaded();
    expect(screen.getByText(/Set by the/).textContent).toBe(
      "Set by the TIERPLAN_OTHER_WRITES environment variable.",
    );
    expect(screen.getByText(/Stored value:/).textContent).toBe(
      "Stored value: off, used if TIERPLAN_OTHER_WRITES is removed.",
    );
    expect(document.body.textContent).not.toContain("TIERPLAN_API_TOKEN_WRITES");
  });

  it("says write tokens have no effect while API tokens are off, from the saved value (D-14)", async () => {
    // held starts with API tokens off.
    renderCard();
    const toggle = await writesLoaded();
    const note = screen.getByText("API tokens are turned off, so this has no effect for now.");
    expect(toggle.getAttribute("aria-describedby")).toContain(note.id);
    // Still operable: an admin may prepare it.
    expect((toggle as HTMLButtonElement).disabled).toBe(false);
  });

  it("does not show the no-effect note while API tokens are on, or from an unsaved draft (D-14)", async () => {
    held = { enabled: true, storedEnabled: true, locked: false };
    renderCard();
    const tokens = await loaded();
    await writesLoaded();
    expect(screen.queryByText(/has no effect for now/)).toBeNull();
    // Switching the API tokens draft off does not change what the saved value says.
    fireEvent.click(tokens);
    expect(screen.queryByText(/has no effect for now/)).toBeNull();
  });

  it("shows the read-only note once and makes both switches read-only (UC-25)", async () => {
    me = makeMe({ permissions: { global: ["settings.read"], environments: {} } });
    renderCard();
    const tokens = await loaded();
    const writes = await writesLoaded();
    await waitFor(() =>
      expect(screen.getAllByText("You can view these settings but not change them.")).toHaveLength(
        1,
      ),
    );
    expect((tokens as HTMLButtonElement).disabled).toBe(true);
    expect((writes as HTMLButtonElement).disabled).toBe(true);
    expect(screen.queryByRole("button", { name: "Save write token setting" })).toBeNull();
    fireEvent.click(writes);
    expect(writePuts()).toHaveLength(0);
  });

  it("leaves the API tokens section alone when a write token save goes through (D-14)", async () => {
    held = { enabled: true, storedEnabled: true, locked: false };
    renderCard();
    const tokens = await loaded();
    const writes = await writesLoaded();
    fireEvent.click(writes);
    fireEvent.click(saveWrites());
    fireEvent.click(await screen.findByRole("button", { name: "Turn off write tokens" }));
    await waitFor(() => expect(toastSuccess).toHaveBeenCalledWith("Write tokens turned off."));
    expect(tokens.getAttribute("aria-checked")).toBe("true");
    expect(save().getAttribute("aria-disabled")).toBe("true");
    expect(tokenPuts()).toHaveLength(0);
  });
});

describe("the link to every token on the server", () => {
  const LINE = "See every token on this server and revoke any of them.";

  it("ends the card for an instance admin, below the write tokens section", async () => {
    renderCard();
    await writesLoaded();
    const link = await screen.findByRole("link", { name: "Review all API tokens" });
    expect(link.getAttribute("href")).toBe("/settings/access/tokens");
    const line = screen.getByText(LINE);
    expect(line.className).toContain("text-muted-foreground");
    // The line and the link stack in a column that wraps, and the link is a 44px target on a phone.
    expect(link.parentElement).toBe(line.parentElement);
    expect(link.parentElement?.className).toContain("flex-col");
    expect(link.className).toContain("max-md:min-h-11");
    // It comes after the last switch of the card, and is in no form or fieldset.
    const writes = screen.getByRole("switch", { name: "Allow write tokens" });
    expect(writes.compareDocumentPosition(link) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(link.closest("fieldset")).toBeNull();
    expect(link.closest("form")).toBeNull();
  });

  it("is not in the document for a person who can read settings but not manage users", async () => {
    me = makeMe({ permissions: { global: ["settings.read"], environments: {} } });
    renderCard();
    await writesLoaded();
    expect(screen.queryByText(LINE)).toBeNull();
    expect(screen.queryByRole("link", { name: "Review all API tokens" })).toBeNull();
  });

  it("shows with the card while its settings are loading", async () => {
    getAnswer = () => new Promise<Response>(() => {});
    getWritesAnswer = () => new Promise<Response>(() => {});
    renderCard();
    expect(await screen.findByRole("link", { name: "Review all API tokens" })).toBeTruthy();
    expect(screen.getByText(LINE)).toBeTruthy();
  });

  it("shows beside the card's own error when the settings cannot be read", async () => {
    getAnswer = () => Response.json({}, { status: 500 });
    getWritesAnswer = () => Response.json({}, { status: 500 });
    renderCard();
    expect(await screen.findByText("Couldn't load this setting.")).toBeTruthy();
    expect(screen.getByRole("link", { name: "Review all API tokens" })).toBeTruthy();
  });

  it("sends no PUT when it is used, with a draft open", async () => {
    renderCard();
    const toggle = await loaded();
    fireEvent.click(toggle);
    expect(screen.getByText("Saving turns API tokens on.")).toBeTruthy();
    fireEvent.click(screen.getByRole("link", { name: "Review all API tokens" }));
    await act(async () => {});
    expect(puts()).toEqual([]);
  });
});
