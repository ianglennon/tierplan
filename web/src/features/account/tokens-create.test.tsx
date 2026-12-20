// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import { Toaster } from "@/components/ui/sonner";
import { TooltipProvider } from "@/components/ui/tooltip";
import { TokensDialog } from "@/features/account/tokens-dialog";
import "@/i18n";

// An obviously fake 53-character secret: tpu_ and 49 more characters.
const SECRET = `tpu_${"FAKETOKEN".repeat(6).slice(0, 49)}`;
const NOW = new Date(2026, 11, 15, 10, 0, 0);
const DAY_MS = 24 * 60 * 60 * 1000;

function token(over: Record<string, unknown> = {}) {
  return {
    id: "t".repeat(32),
    name: "Existing",
    hint: "tpu_…FAKE",
    mode: "read",
    envScope: "all",
    createdAt: NOW.toISOString(),
    expired: false,
    ...over,
  };
}

let tokens: Array<Record<string, unknown>>;
let enabled: boolean;
let writes: boolean;
let lists: number;
let posts: Array<Record<string, unknown>>;
// What the environments list answers: the environments the owner can see now.
let environments: Array<{ id: string; name: string }>;
let envStatus: number;
// How the next create is answered.
let create: (body: Record<string, unknown>) => Response | Promise<Response>;

function created(body: Record<string, unknown>): Response {
  const made = token({
    id: "n".repeat(32),
    name: body.name,
    hint: "tpu_…FAKE",
    ...(body.expiresAt ? { expiresAt: body.expiresAt } : {}),
  });
  tokens = [made, ...tokens];
  return Response.json({ token: made, secret: SECRET }, { status: 201 });
}

const problem = (status: number, type: string, detail = "") =>
  Response.json({ status, type, title: type, detail }, { status });

beforeEach(() => {
  vi.useFakeTimers({ toFake: ["Date"] });
  vi.setSystemTime(NOW);
  tokens = [token()];
  enabled = true;
  writes = true;
  lists = 0;
  posts = [];
  environments = [
    { id: "env-a", name: "Alpha" },
    { id: "env-b", name: "Bravo" },
    { id: "env-c", name: "Charlie" },
  ];
  envStatus = 200;
  create = created;
  setCsrfToken("csrf-1");
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      if (path === "/api/me/tokens" && req.method === "GET") {
        lists += 1;
        return Response.json({
          apiTokensEnabled: enabled,
          apiTokenWritesEnabled: writes,
          tokens,
        });
      }
      if (path === "/api/me/tokens" && req.method === "POST") {
        const body = (await req.json()) as Record<string, unknown>;
        posts.push(body);
        return create(body);
      }
      if (path === "/api/environments" && req.method === "GET") {
        if (envStatus !== 200) return Response.json({}, { status: envStatus });
        return Response.json({ items: environments });
      }
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  queryClient.clear();
  setCsrfToken(null);
  localStorage.clear();
  sessionStorage.clear();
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

// openCreate opens the dialog and its create view.
async function openCreate() {
  const onOpenChange = renderDialog();
  const list = await screen.findByRole("dialog", { name: "API tokens" });
  await within(list).findByText("Existing");
  const button = within(list).getByRole("button", { name: "Create token" }) as HTMLButtonElement;
  await waitFor(() => expect(button.disabled).toBe(false));
  fireEvent.click(button);
  const d = await screen.findByRole("dialog", { name: "Create an API token" });
  return { d, onOpenChange };
}

const nameInput = (d: HTMLElement) => within(d).getByLabelText("Name") as HTMLInputElement;
const submitButton = (d: HTMLElement) =>
  within(d).getByRole("button", { name: /^(Create token|Creating…)$/ }) as HTMLButtonElement;

const radio = (d: HTMLElement, name: string) =>
  within(d).getByRole("radio", { name }) as HTMLButtonElement;
const passwordInput = (d: HTMLElement) =>
  within(d).getByLabelText("Current password") as HTMLInputElement;

function type(d: HTMLElement, name: string) {
  fireEvent.change(nameInput(d), { target: { value: name } });
}

async function chooseExpiry(d: HTMLElement, option: string) {
  fireEvent.keyDown(within(d).getByRole("combobox", { name: "Expires" }), { key: "Enter" });
  const options = await screen.findAllByRole("option");
  fireEvent.click(options.find((o) => o.textContent === option) as HTMLElement);
}

async function chooseEnvScope(d: HTMLElement, option: string) {
  fireEvent.keyDown(within(d).getByRole("combobox", { name: "Environments" }), { key: "Enter" });
  const options = await screen.findAllByRole("option");
  fireEvent.click(options.find((o) => o.textContent === option) as HTMLElement);
}

// submit sends the form and waits for the show-once panel.
async function createToken(d: HTMLElement, name = "Homepage") {
  type(d, name);
  fireEvent.click(submitButton(d));
  return screen.findByRole("dialog", { name: "Token created" });
}

// everythingHeld is every place the SPA could keep a value, as text.
function everythingHeld(): string {
  const cache = queryClient
    .getQueryCache()
    .getAll()
    .map((q) => JSON.stringify(q.state.data ?? null));
  const mutations = queryClient
    .getMutationCache()
    .getAll()
    .map((m) => JSON.stringify(m.state));
  return [
    ...cache,
    ...mutations,
    JSON.stringify({ ...localStorage }),
    JSON.stringify({ ...sessionStorage }),
    window.location.href,
  ].join("\n");
}

describe("create a token, see it once, Done (the tracer, D-17)", () => {
  it("creates, shows the whole secret once, and Done returns to a list with the new row", async () => {
    const { d } = await openCreate();
    expect(
      within(d).getByText(
        "Give it a name you'll recognise, such as the script or dashboard that will use it.",
      ),
    ).toBeTruthy();
    expect(radio(d, "Read-only").getAttribute("aria-checked")).toBe("true");
    expect(within(d).getByRole("combobox", { name: "Environments" }).textContent).toContain(
      "All environments",
    );

    const panel = await createToken(d);

    expect(posts).toHaveLength(1);
    expect(posts[0]?.name).toBe("Homepage");
    expect(within(panel).getByText(SECRET)).toBeTruthy();
    expect(SECRET).toHaveLength(53);
    const copy = within(panel).getByRole("button", { name: "Copy the API token" });
    await waitFor(() => expect(document.activeElement).toBe(copy));
    expect(within(panel).getByText("You won't see this token again")).toBeTruthy();
    expect(within(panel).getByText("Homepage")).toBeTruthy();

    fireEvent.click(within(panel).getByRole("button", { name: "Done" }));

    const list = await screen.findByRole("dialog", { name: "API tokens" });
    expect(await within(list).findByText("Homepage")).toBeTruthy();
    expect(within(list).queryByText(SECRET)).toBeNull();
    await waitFor(() =>
      expect(document.activeElement).toBe(
        within(list).getByRole("button", { name: "Create token" }),
      ),
    );
  });
});

describe("a token for chosen environments (D-05, the tracer)", () => {
  it("creates a token for one chosen environment and shows it once", async () => {
    const { d } = await openCreate();
    await chooseEnvScope(d, "Chosen environments");
    const alpha = (await within(d).findByRole("checkbox", { name: "Alpha" })) as HTMLButtonElement;
    fireEvent.click(alpha);
    const panel = await createToken(d);

    expect(posts).toHaveLength(1);
    expect(posts[0]?.envScope).toBe("listed");
    expect(posts[0]?.envIds).toEqual(["env-a"]);
    expect(within(panel).getByText(SECRET)).toBeTruthy();
  });
});

describe("the environments rules of the form (D-05, UC-41-08 to UC-41-16)", () => {
  const checklist = (d: HTMLElement) =>
    within(d).getByRole("group", { name: "Environments this token can use" });
  const scope = (d: HTMLElement) => within(d).getByRole("combobox", { name: "Environments" });
  const envError =
    "One of those environments is no longer available. Check your choices and try again.";

  it("says what All environments means and how Chosen differs, and keeps the checklist hidden for All", async () => {
    const { d } = await openCreate();
    expect(
      within(d).getByText(
        "It can use every environment you can see, including environments added later.",
      ),
    ).toBeTruthy();
    expect(within(d).queryByRole("group", { name: "Environments this token can use" })).toBeNull();

    await chooseEnvScope(d, "Chosen environments");
    expect(
      within(d).getByText(
        "It can use only the environments you tick. Environments added later aren't included.",
      ),
    ).toBeTruthy();
    expect(checklist(d)).toBeTruthy();
  });

  it("moves focus to the first checkbox when Chosen environments is picked", async () => {
    const { d } = await openCreate();
    await chooseEnvScope(d, "Chosen environments");
    const first = await within(d).findByRole("checkbox", { name: "Alpha" });
    await waitFor(() => expect(document.activeElement).toBe(first));
  });

  it("sends envScope all and no envIds key for All environments", async () => {
    const { d } = await openCreate();
    await createToken(d);
    expect(posts[0]?.envScope).toBe("all");
    expect("envIds" in (posts[0] ?? {})).toBe(false);
  });

  it("keeps the ticks when All is chosen again, sends no envIds, and shows them again for Chosen (UC-41-11)", async () => {
    const { d } = await openCreate();
    await chooseEnvScope(d, "Chosen environments");
    fireEvent.click(await within(d).findByRole("checkbox", { name: "Bravo" }));
    await chooseEnvScope(d, "All environments");
    expect(within(d).queryByRole("group", { name: "Environments this token can use" })).toBeNull();

    await chooseEnvScope(d, "Chosen environments");
    const bravo = await within(d).findByRole("checkbox", { name: "Bravo" });
    expect(bravo.getAttribute("aria-checked")).toBe("true");
    expect(within(d).getByText("1 selected")).toBeTruthy();

    await chooseEnvScope(d, "All environments");
    await createToken(d);
    expect(posts[0]?.envScope).toBe("all");
    expect("envIds" in (posts[0] ?? {})).toBe(false);
  });

  it("sends the ticked IDs, in the order they were ticked, with envScope listed", async () => {
    const { d } = await openCreate();
    await chooseEnvScope(d, "Chosen environments");
    fireEvent.click(await within(d).findByRole("checkbox", { name: "Charlie" }));
    fireEvent.click(within(d).getByRole("checkbox", { name: "Alpha" }));
    await createToken(d);
    expect(posts[0]?.envScope).toBe("listed");
    expect(posts[0]?.envIds).toEqual(["env-c", "env-a"]);
  });

  it("refuses Chosen with nothing ticked, sends nothing and focuses the first checkbox (UC-41-08)", async () => {
    const { d } = await openCreate();
    await chooseEnvScope(d, "Chosen environments");
    const first = await within(d).findByRole("checkbox", { name: "Alpha" });
    type(d, "Homepage");
    fireEvent.click(submitButton(d));

    expect(await within(d).findByText("Pick at least one environment.")).toBeTruthy();
    expect(posts).toHaveLength(0);
    await waitFor(() => expect(document.activeElement).toBe(first));

    fireEvent.click(first);
    await waitFor(() => expect(within(d).queryByText("Pick at least one environment.")).toBeNull());
  });

  it("disables Chosen environments with its reason when the owner sees none, and stays on All (UC-41-14)", async () => {
    environments = [];
    const { d } = await openCreate();
    expect(
      await within(d).findByText(
        "You can't see any environments yet, so there's nothing to choose.",
      ),
    ).toBeTruthy();
    fireEvent.keyDown(scope(d), { key: "Enter" });
    const options = await screen.findAllByRole("option");
    const chosen = options.find((o) => o.textContent === "Chosen environments") as HTMLElement;
    expect(chosen.getAttribute("aria-disabled")).toBe("true");
    // A click on a disabled item chooses nothing; Esc closes the list.
    fireEvent.click(chosen);
    fireEvent.keyDown(screen.getByRole("listbox"), { key: "Escape" });
    await waitFor(() => expect(screen.queryByRole("listbox")).toBeNull());
    expect(scope(d).textContent).toContain("All environments");
    expect(within(d).queryByRole("group", { name: "Environments this token can use" })).toBeNull();
  });

  it("lets Create work for All environments while the list loads (UC-41-15)", async () => {
    // The list never answers.
    const real = globalThis.fetch;
    vi.stubGlobal(
      "fetch",
      vi.fn((req: Request) =>
        new URL(req.url).pathname === "/api/environments"
          ? new Promise<Response>(() => {})
          : real(req),
      ),
    );
    const { d } = await openCreate();
    const panel = await createToken(d);
    expect(posts[0]?.envScope).toBe("all");
    expect(within(panel).getByText(SECRET)).toBeTruthy();
  });

  it("blocks Chosen when the list failed to load, and still lets All through (UC-41-16)", async () => {
    queryClient.setQueryDefaults(["environments"], { retry: false });
    try {
      envStatus = 500;
      const { d } = await openCreate();
      await chooseEnvScope(d, "Chosen environments");
      const alert = await within(d).findByText("Couldn't load your environments.");
      expect(within(checklist(d)).getByText("Couldn't load your environments.")).toBe(alert);
      type(d, "Homepage");
      fireEvent.click(submitButton(d));

      expect(await within(d).findByText("Pick at least one environment.")).toBeTruthy();
      expect(posts).toHaveLength(0);

      await chooseEnvScope(d, "All environments");
      await createToken(d);
      expect(posts[0]?.envScope).toBe("all");
    } finally {
      queryClient.setQueryDefaults(["environments"], { retry: 1 });
    }
  });

  it("puts env_not_found on the checklist, reads the list again, drops the missing tick and focuses the checklist (UC-41-10)", async () => {
    create = () => {
      // Alpha is deleted between the render and the create.
      environments = environments.filter((env) => env.id !== "env-a");
      return Response.json(
        {
          status: 422,
          title: "Unprocessable Entity",
          errors: [{ location: "body.envIds", message: "env_not_found" }],
        },
        { status: 422 },
      );
    };
    const { d } = await openCreate();
    await chooseEnvScope(d, "Chosen environments");
    fireEvent.click(await within(d).findByRole("checkbox", { name: "Alpha" }));
    fireEvent.click(within(d).getByRole("checkbox", { name: "Bravo" }));
    expect(within(d).getByText("2 selected")).toBeTruthy();
    type(d, "Homepage");
    fireEvent.click(submitButton(d));

    expect(await within(d).findByText(envError)).toBeTruthy();
    await waitFor(() => expect(within(d).queryByRole("checkbox", { name: "Alpha" })).toBeNull());
    expect(within(d).getByText("1 selected")).toBeTruthy();
    expect(within(d).getByRole("checkbox", { name: "Bravo" }).getAttribute("aria-checked")).toBe(
      "true",
    );
    expect(checklist(d).contains(document.activeElement)).toBe(true);
    expect(within(d).getByText(envError)).toBeTruthy();
    expect(nameInput(d).value).toBe("Homepage");

    // The next try sends what is left.
    create = created;
    fireEvent.click(submitButton(d));
    await screen.findByRole("dialog", { name: "Token created" });
    expect(posts.at(-1)?.envIds).toEqual(["env-b"]);
  });
});

describe("a read and write token (D-01, D-02)", () => {
  const PASSWORD = "correct horse battery";

  it("creates a read-write token with the password, shows it once and keeps the password nowhere", async () => {
    const { d } = await openCreate();
    expect(within(d).queryByLabelText("Current password")).toBeNull();

    fireEvent.click(radio(d, "Read and write"));
    expect(radio(d, "Read and write").getAttribute("aria-checked")).toBe("true");
    fireEvent.change(passwordInput(d), { target: { value: PASSWORD } });
    const panel = await createToken(d);

    expect(posts).toHaveLength(1);
    expect(posts[0]?.mode).toBe("write");
    expect(posts[0]?.currentPassword).toBe(PASSWORD);
    expect(within(panel).getByText(SECRET)).toBeTruthy();
    expect(everythingHeld()).not.toContain(PASSWORD);
  });
});

describe("the Access choice and the password (D-01, D-02, D-16)", () => {
  const PASSWORD = "correct horse battery";

  // writeToken picks Read and write and types the password, leaving the name to the caller.
  function pickWrite(d: HTMLElement, password = PASSWORD) {
    fireEvent.click(radio(d, "Read and write"));
    if (password !== "") fireEvent.change(passwordInput(d), { target: { value: password } });
  }

  const consoleSpies = () =>
    (["log", "error", "warn", "info", "debug"] as const).map((m) =>
      vi.spyOn(console, m).mockImplementation(() => {}),
    );
  const consoleSaw = (spies: ReturnType<typeof consoleSpies>, text: string) =>
    spies.some((spy) => spy.mock.calls.some((call) => JSON.stringify(call).includes(text)));

  it("asks for the password on Read and write with the helper, and does not move focus (UC-41-11)", async () => {
    const { d } = await openCreate();
    expect(radio(d, "Read-only").getAttribute("aria-checked")).toBe("true");
    radio(d, "Read-only").focus();
    fireEvent.keyDown(radio(d, "Read-only"), { key: "ArrowDown" });
    fireEvent.click(radio(d, "Read and write"));

    const field = passwordInput(d);
    expect(field.autocomplete).toBe("current-password");
    expect(
      within(d).getByText("Enter your password again to create a token that can make changes."),
    ).toBeTruthy();
    expect(document.activeElement).not.toBe(field);
    expect(d.contains(document.activeElement)).toBe(true);
    expect(within(d).getByRole("button", { name: "Show password" })).toBeTruthy();
  });

  it("keeps the two descriptions whole inside their cards (UC-41-12)", async () => {
    const { d } = await openCreate();
    for (const name of ["Read-only", "Read and write"]) {
      const description = d.querySelector(`#${radio(d, name).getAttribute("aria-describedby")}`);
      expect(description?.textContent?.length).toBeGreaterThan(40);
      expect(description?.className).not.toMatch(/truncate|line-clamp|text-ellipsis/);
      expect(description?.parentElement?.className).toMatch(/\bmin-w-0\b/);
    }
  });

  it("refuses Read and write without a password and sends nothing (UC-41-08)", async () => {
    const { d } = await openCreate();
    pickWrite(d, "");
    type(d, "Homepage");
    fireEvent.click(submitButton(d));
    expect(await within(d).findByText("Enter your current password.")).toBeTruthy();
    expect(passwordInput(d).getAttribute("aria-invalid")).toBe("true");
    expect(posts).toHaveLength(0);
  });

  it("drops the password when Read-only is chosen again and sends a read body (UC-41-11)", async () => {
    const { d } = await openCreate();
    pickWrite(d);
    fireEvent.click(radio(d, "Read-only"));
    expect(within(d).queryByLabelText("Current password")).toBeNull();
    await createToken(d);
    expect(posts[0]?.mode).toBe("read");
    expect("currentPassword" in (posts[0] ?? {})).toBe(false);
  });

  it("sends a read token as mode read with no password key (D-01)", async () => {
    const { d } = await openCreate();
    await createToken(d);
    expect(posts[0]?.mode).toBe("read");
    expect("currentPassword" in (posts[0] ?? {})).toBe(false);
  });

  it("disables the fieldset and ignores a second submit while a write token is created (UC-41-09)", async () => {
    let finish: (r: Response) => void = () => {};
    create = () =>
      new Promise<Response>((resolve) => {
        finish = resolve;
      });
    const { d, onOpenChange } = await openCreate();
    pickWrite(d);
    type(d, "Homepage");
    fireEvent.click(submitButton(d));

    await within(d).findByText("Creating…");
    expect(d.querySelector("fieldset")?.disabled).toBe(true);
    expect(passwordInput(d).matches(":disabled")).toBe(true);
    expect(within(d).getByRole("button", { name: "Discard draft" }).matches(":disabled")).toBe(
      true,
    );
    fireEvent.keyDown(d, { key: "Escape" });
    fireEvent.submit(d.querySelector("form") as HTMLFormElement);
    expect(onOpenChange).not.toHaveBeenCalled();

    finish(created({ name: "Homepage" }));
    await screen.findByRole("dialog", { name: "Token created" });
    expect(posts).toHaveLength(1);
  });

  it("puts a wrong password on the field, clears it and focuses it (UC-41-10)", async () => {
    create = () =>
      Response.json(
        {
          status: 422,
          title: "Unprocessable Entity",
          errors: [{ location: "body.currentPassword", message: "current_password_incorrect" }],
        },
        { status: 422 },
      );
    const spies = consoleSpies();
    const { d } = await openCreate();
    pickWrite(d);
    type(d, "Homepage");
    fireEvent.click(submitButton(d));

    expect(await within(d).findByText("Your current password is incorrect.")).toBeTruthy();
    expect(passwordInput(d).value).toBe("");
    await waitFor(() => expect(document.activeElement).toBe(passwordInput(d)));
    expect(nameInput(d).value).toBe("Homepage");
    expect(radio(d, "Read and write").getAttribute("aria-checked")).toBe("true");
    expect(everythingHeld()).not.toContain(PASSWORD);
    expect(consoleSaw(spies, PASSWORD)).toBe(false);
  });

  it("shows too many attempts above the form, keeps the values and clears the password (UC-41-10)", async () => {
    create = () => problem(429, "rate_limited", "Too many attempts. Wait a minute and try again.");
    const { d } = await openCreate();
    pickWrite(d);
    type(d, "Homepage");
    fireEvent.click(submitButton(d));

    const alert = await within(d).findByRole("alert");
    expect(alert.textContent).toBe("Too many attempts. Wait a minute and try again.");
    expect(passwordInput(d).value).toBe("");
    expect(nameInput(d).value).toBe("Homepage");
    expect(within(d).getByRole("combobox", { name: "Expires" }).textContent).toContain("90 days");
    expect(everythingHeld()).not.toContain(PASSWORD);
  });

  it("on api_writes_disabled shows the alert, refetches the list and resets to Read-only (UC-41-10)", async () => {
    create = () => {
      writes = false;
      return problem(409, "api_writes_disabled");
    };
    const { d } = await openCreate();
    const before = lists;
    pickWrite(d);
    type(d, "Homepage");
    fireEvent.click(submitButton(d));

    expect((await within(d).findByRole("alert")).textContent).toBe(
      "Write tokens are turned off, so a token that can write can't be created. Create a read-only token instead.",
    );
    await waitFor(() => expect(lists).toBeGreaterThan(before));
    expect(radio(d, "Read-only").getAttribute("aria-checked")).toBe("true");
    expect(within(d).queryByLabelText("Current password")).toBeNull();
    await waitFor(() => expect(radio(d, "Read and write").disabled).toBe(true));
    expect(
      within(d).getByText(
        "Write tokens are turned off by an admin, so this isn't available. Create a read-only token, or ask an admin to turn write tokens on.",
      ),
    ).toBeTruthy();
    expect(nameInput(d).value).toBe("Homepage");
    expect(everythingHeld()).not.toContain(PASSWORD);
  });

  it("disables the write card with the replacement text when the list says writes are off (D-16)", async () => {
    writes = false;
    const { d } = await openCreate();
    expect(radio(d, "Read and write").disabled).toBe(true);
    expect(radio(d, "Read-only").getAttribute("aria-checked")).toBe("true");
    expect(
      within(d).getByText(
        "Write tokens are turned off by an admin, so this isn't available. Create a read-only token, or ask an admin to turn write tokens on.",
      ),
    ).toBeTruthy();
    fireEvent.click(radio(d, "Read and write"));
    expect(within(d).queryByLabelText("Current password")).toBeNull();
    await createToken(d);
    expect(posts[0]?.mode).toBe("read");
  });

  it("keeps the password out of every store and the console, after a 422 and after success", async () => {
    const spies = consoleSpies();
    const { d } = await openCreate();
    pickWrite(d);
    const panel = await createToken(d);
    expect(within(panel).getByText(SECRET)).toBeTruthy();
    expect(everythingHeld()).not.toContain(PASSWORD);
    expect(
      queryClient
        .getMutationCache()
        .getAll()
        .every((m) => m.state.status === "idle" && m.state.variables === undefined),
    ).toBe(true);
    expect(document.body.textContent).not.toContain(PASSWORD);
    expect(consoleSaw(spies, PASSWORD)).toBe(false);
    expect(document.querySelector("[data-sonner-toast]")).toBeNull();
  });

  it("holds no password after a refused attempt, in the mutation cache either", async () => {
    create = () => problem(500, "internal");
    const { d } = await openCreate();
    pickWrite(d);
    type(d, "Homepage");
    fireEvent.click(submitButton(d));
    await within(d).findByRole("alert");
    expect(everythingHeld()).not.toContain(PASSWORD);
  });

  it("forgets the password when the form unmounts", async () => {
    const { d } = await openCreate();
    pickWrite(d);
    type(d, "Homepage");
    fireEvent.click(within(d).getByRole("button", { name: "Discard draft" }));
    const list = await screen.findByRole("dialog", { name: "API tokens" });
    fireEvent.click(within(list).getByRole("button", { name: "Create token" }));
    const again = await screen.findByRole("dialog", { name: "Create an API token" });
    expect(radio(again, "Read-only").getAttribute("aria-checked")).toBe("true");
    fireEvent.click(radio(again, "Read and write"));
    expect(passwordInput(again).value).toBe("");
    expect(everythingHeld()).not.toContain(PASSWORD);
  });
});

describe("the show-once panel at a narrow width (UC-16)", () => {
  // DialogContent is a grid. Its child holding the token keeps min-width: auto
  // by default, so the 53-character token sets the column's minimum and the
  // dialog grows past a 320px screen. jsdom cannot lay out, so this pins the
  // property that prevents it; the 320px screenshot is the visual check.
  it("lets the dialog's grid item that holds the token shrink, so the token scrolls in its block", async () => {
    const { d } = await openCreate();
    const panel = await createToken(d);
    const pre = within(panel).getByText(SECRET).closest("pre");
    let item: HTMLElement | null | undefined = pre;
    while (item && item.parentElement !== d) item = item.parentElement;
    expect(item, "the token sits inside the dialog").toBeTruthy();
    expect(item?.className).toMatch(/\bmin-w-0\b/);
  });
});

describe("validation (UC-08, UC-13)", () => {
  it.each(["", "   "])(
    "refuses the name %j with the required error and sends nothing",
    async (value) => {
      const { d } = await openCreate();
      type(d, value);
      fireEvent.click(submitButton(d));
      expect(await within(d).findByText("Enter a name.")).toBeTruthy();
      expect(posts).toHaveLength(0);
      expect(nameInput(d).getAttribute("aria-invalid")).toBe("true");
    },
  );

  it("caps the name field at 64 characters", async () => {
    const { d } = await openCreate();
    expect(nameInput(d).maxLength).toBe(64);
    expect(nameInput(d).autocomplete).toBe("off");
  });

  it("sends the trimmed name", async () => {
    const { d } = await openCreate();
    await createToken(d, "  Homepage  ");
    expect(posts[0]?.name).toBe("Homepage");
  });
});

describe("while creating (UC-09)", () => {
  it("disables the fieldset, ignores Esc, Discard draft and a second submit", async () => {
    let finish: (r: Response) => void = () => {};
    create = () =>
      new Promise<Response>((resolve) => {
        finish = resolve;
      });
    const { d, onOpenChange } = await openCreate();
    type(d, "Homepage");
    fireEvent.click(submitButton(d));

    await within(d).findByText("Creating…");
    expect(d.querySelector("fieldset")?.disabled).toBe(true);
    expect(within(d).getByRole("button", { name: "Discard draft" }).matches(":disabled")).toBe(
      true,
    );
    fireEvent.keyDown(d, { key: "Escape" });
    fireEvent.submit(d.querySelector("form") as HTMLFormElement);
    expect(onOpenChange).not.toHaveBeenCalled();
    expect(screen.getByRole("dialog", { name: "Create an API token" })).toBeTruthy();

    finish(created({ name: "Homepage" }));
    await screen.findByRole("dialog", { name: "Token created" });
    expect(posts).toHaveLength(1);
  });
});

describe("errors (UC-10, UC-30)", () => {
  it("puts a taken name on Name and focuses it", async () => {
    create = () => problem(409, "token_name_taken");
    const { d } = await openCreate();
    type(d, "Existing");
    fireEvent.click(submitButton(d));
    expect(
      await within(d).findByText("You already have a token with this name. Pick another."),
    ).toBeTruthy();
    await waitFor(() => expect(document.activeElement).toBe(nameInput(d)));
    expect(nameInput(d).value).toBe("Existing");
  });

  it("shows the limit with the count above the form and keeps the values", async () => {
    create = () => problem(409, "token_limit", "You have 50 tokens. Revoke one.");
    const { d } = await openCreate();
    type(d, "Homepage");
    fireEvent.click(submitButton(d));
    const alert = await within(d).findByRole("alert");
    expect(alert.textContent).toBe(
      "You have 50 tokens. Revoke one you no longer use, then try again.",
    );
    expect(nameInput(d).value).toBe("Homepage");
  });

  it("shows common.mutationFailed for a 500", async () => {
    create = () => problem(500, "internal");
    const { d } = await openCreate();
    type(d, "Homepage");
    fireEvent.click(submitButton(d));
    expect((await within(d).findByRole("alert")).textContent).toBe(
      "Something went wrong. Try again.",
    );
    expect(nameInput(d).value).toBe("Homepage");
  });

  it("shows common.errors.unreachable when the request itself fails", async () => {
    create = () => Promise.reject(new TypeError("network"));
    const { d } = await openCreate();
    type(d, "Homepage");
    fireEvent.click(submitButton(d));
    expect((await within(d).findByRole("alert")).textContent).toBe(
      "Can't reach TierPlan. Check your connection and try again.",
    );
  });

  it("returns to the list with the switch-off notice and Create token disabled on api_tokens_disabled", async () => {
    create = () => {
      enabled = false;
      return problem(409, "api_tokens_disabled");
    };
    const { d } = await openCreate();
    type(d, "Homepage");
    fireEvent.click(submitButton(d));

    const list = await screen.findByRole("dialog", { name: "API tokens" });
    expect(await within(list).findByText("API tokens are turned off")).toBeTruthy();
    expect(
      (within(list).getByRole("button", { name: "Create token" }) as HTMLButtonElement).disabled,
    ).toBe(true);
    expect(
      within(list).queryByText("API tokens are turned off, so a new token can't be created."),
    ).toBeNull();
    // The dialog is still usable: Close is the focus fallback.
    await waitFor(() => expect(list.contains(document.activeElement)).toBe(true));
  });

  it("Discard draft returns to the list and discards the draft", async () => {
    const { d } = await openCreate();
    type(d, "Draft");
    fireEvent.click(within(d).getByRole("button", { name: "Discard draft" }));
    const list = await screen.findByRole("dialog", { name: "API tokens" });
    await waitFor(() =>
      expect(document.activeElement).toBe(
        within(list).getByRole("button", { name: "Create token" }),
      ),
    );
    fireEvent.click(within(list).getByRole("button", { name: "Create token" }));
    const again = await screen.findByRole("dialog", { name: "Create an API token" });
    expect(nameInput(again).value).toBe("");
    expect(posts).toHaveLength(0);
  });
});

describe("expiry (UC-11)", () => {
  it("defaults to 90 days and sends 90 days after now", async () => {
    const { d } = await openCreate();
    expect(within(d).getByRole("combobox", { name: "Expires" }).textContent).toContain("90 days");
    expect(
      within(d).getByText(
        `Expires on ${new Date(NOW.getTime() + 90 * DAY_MS).toLocaleDateString()}.`,
      ),
    ).toBeTruthy();
    await createToken(d);
    expect(posts[0]?.expiresAt).toBe(new Date(NOW.getTime() + 90 * DAY_MS).toISOString());
  });

  it("sends 30 days for the 30 day preset", async () => {
    const { d } = await openCreate();
    await chooseExpiry(d, "30 days");
    await createToken(d);
    expect(posts[0]?.expiresAt).toBe(new Date(NOW.getTime() + 30 * DAY_MS).toISOString());
  });

  it("reveals the date for Custom date, with min today, and sends the end of that local day", async () => {
    const { d } = await openCreate();
    expect(within(d).queryByLabelText("Expiry date")).toBeNull();
    await chooseExpiry(d, "Custom date");

    const date = (await within(d).findByLabelText("Expiry date")) as HTMLInputElement;
    expect(date.type).toBe("date");
    expect(date.min).toBe("2026-12-15");
    expect(within(d).getByText("The token works until the end of this day.")).toBeTruthy();
    await waitFor(() => expect(document.activeElement).toBe(date));

    fireEvent.change(date, { target: { value: "2026-12-31" } });
    await createToken(d);
    expect(posts[0]?.expiresAt).toBe(new Date(2026, 11, 31, 23, 59, 59, 999).toISOString());
  });

  it("refuses a custom date that has passed, or none, and sends nothing", async () => {
    const { d } = await openCreate();
    await chooseExpiry(d, "Custom date");
    const date = (await within(d).findByLabelText("Expiry date")) as HTMLInputElement;
    type(d, "Homepage");

    fireEvent.click(submitButton(d));
    expect(await within(d).findByText("Pick a date that hasn't passed.")).toBeTruthy();

    fireEvent.change(date, { target: { value: "2026-12-14" } });
    fireEvent.click(submitButton(d));
    await waitFor(() => expect(date.getAttribute("aria-invalid")).toBe("true"));
    expect(posts).toHaveLength(0);
  });

  it("links the custom-date error to its input (IN-01)", async () => {
    const { d } = await openCreate();
    await chooseExpiry(d, "Custom date");
    const date = (await within(d).findByLabelText("Expiry date")) as HTMLInputElement;
    expect(date.getAttribute("aria-describedby")).toBeNull();
    type(d, "Homepage");
    fireEvent.click(submitButton(d));
    const message = await within(d).findByText("Pick a date that hasn't passed.");
    expect(message.id).toBe("token-create-date-error");
    expect(date.getAttribute("aria-describedby")).toBe("token-create-date-error");
  });

  it("caps the custom date and refuses one beyond the cap, without a RangeError", async () => {
    const { d } = await openCreate();
    await chooseExpiry(d, "Custom date");
    const date = (await within(d).findByLabelText("Expiry date")) as HTMLInputElement;
    expect(date.max).toBe("2125-12-15");
    type(d, "Homepage");

    for (const far of ["2200-01-01", "9999-12-31", "275760-09-13"]) {
      fireEvent.change(date, { target: { value: far } });
      fireEvent.click(submitButton(d));
      expect(await within(d).findByText("Pick a date less than 100 years ahead.")).toBeTruthy();
      expect(posts).toHaveLength(0);
    }
  });

  it("hides the date again for a preset", async () => {
    const { d } = await openCreate();
    await chooseExpiry(d, "Custom date");
    await within(d).findByLabelText("Expiry date");
    await chooseExpiry(d, "365 days");
    await waitFor(() => expect(within(d).queryByLabelText("Expiry date")).toBeNull());
  });

  it("sends null for Never and says it works until revoked", async () => {
    const { d } = await openCreate();
    await chooseExpiry(d, "Never");
    expect(within(d).getByText("Works until you revoke it.")).toBeTruthy();
    const panel = await createToken(d);
    expect(posts[0]?.expiresAt).toBeNull();
    expect(within(panel).getByText("Never")).toBeTruthy();
  });
});

describe("the show-once panel (UC-14, UC-15, UC-17, T-40-34, T-40-35)", () => {
  it("never leaves the secret in the query cache, the mutation cache, storage or the URL", async () => {
    const { d } = await openCreate();
    const panel = await createToken(d);
    expect(within(panel).getByText(SECRET)).toBeTruthy();

    expect(everythingHeld()).not.toContain(SECRET);
    expect(
      queryClient
        .getMutationCache()
        .getAll()
        .every((m) => m.state.status === "idle"),
    ).toBe(true);

    fireEvent.click(within(panel).getByRole("button", { name: "Done" }));
    await screen.findByRole("dialog", { name: "API tokens" });
    expect(everythingHeld()).not.toContain(SECRET);
    expect(document.body.textContent).not.toContain(SECRET);
  });

  it("selects the text and toasts env.copy.failed when the clipboard fails, and logs nothing", async () => {
    const spies = (["log", "error", "warn", "info", "debug"] as const).map((m) =>
      vi.spyOn(console, m).mockImplementation(() => {}),
    );
    vi.stubGlobal("navigator", {
      ...navigator,
      clipboard: { writeText: vi.fn().mockRejectedValue(new Error("denied")) },
    });
    const { d } = await openCreate();
    const panel = await createToken(d);

    fireEvent.click(within(panel).getByRole("button", { name: "Copy the API token" }));

    expect(
      await screen.findByText("Copy failed. Select the text and copy it manually."),
    ).toBeTruthy();
    expect(window.getSelection()?.toString()).toBe(SECRET);
    for (const spy of spies) {
      for (const call of spy.mock.calls) {
        expect(JSON.stringify(call)).not.toContain(SECRET);
      }
    }
  });

  it("copies the whole secret", async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    vi.stubGlobal("navigator", { ...navigator, clipboard: { writeText } });
    const { d } = await openCreate();
    const panel = await createToken(d);
    fireEvent.click(within(panel).getByRole("button", { name: "Copy the API token" }));
    await waitFor(() => expect(writeText).toHaveBeenCalledWith(SECRET));
    expect(await within(panel).findByRole("button", { name: "Copied the API token" })).toBeTruthy();
  });

  it("ignores Esc and a pointer-down outside, and only Done exits", async () => {
    const { d, onOpenChange } = await openCreate();
    const panel = await createToken(d);

    fireEvent.keyDown(panel, { key: "Escape" });
    fireEvent.pointerDown(document.body);
    fireEvent.click(document.body);
    expect(onOpenChange).not.toHaveBeenCalled();
    expect(screen.getByRole("dialog", { name: "Token created" })).toBeTruthy();
    expect(within(panel).getByText(SECRET)).toBeTruthy();

    fireEvent.click(within(panel).getByRole("button", { name: "Done" }));
    await screen.findByRole("dialog", { name: "API tokens" });
    expect(screen.queryByText(SECRET)).toBeNull();
  });

  it("drops the secret when the dialog closes from outside", async () => {
    const onOpenChange = vi.fn();
    const view = render(
      <QueryClientProvider client={queryClient}>
        <TooltipProvider>
          <TokensDialog open onOpenChange={onOpenChange} />
        </TooltipProvider>
      </QueryClientProvider>,
    );
    const list = await screen.findByRole("dialog", { name: "API tokens" });
    await within(list).findByText("Existing");
    const button = within(list).getByRole("button", { name: "Create token" }) as HTMLButtonElement;
    await waitFor(() => expect(button.disabled).toBe(false));
    fireEvent.click(button);
    const d = await screen.findByRole("dialog", { name: "Create an API token" });
    await createToken(d);

    view.rerender(
      <QueryClientProvider client={queryClient}>
        <TooltipProvider>
          <TokensDialog open={false} onOpenChange={onOpenChange} />
        </TooltipProvider>
      </QueryClientProvider>,
    );
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    view.rerender(
      <QueryClientProvider client={queryClient}>
        <TooltipProvider>
          <TokensDialog open onOpenChange={onOpenChange} />
        </TooltipProvider>
      </QueryClientProvider>,
    );
    await screen.findByRole("dialog", { name: "API tokens" });
    expect(document.body.textContent).not.toContain(SECRET);
  });
});
