// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { toast } from "sonner";
import { afterEach, beforeEach, describe, expect, it, type Mock, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import type { VulnIgnore } from "@/api/vuln-ignores";
import { Toaster } from "@/components/ui/sonner";
import { TooltipProvider } from "@/components/ui/tooltip";
import {
  IgnoreDialog,
  type IgnoreDialogProps,
  type IgnoreFinding,
} from "@/features/vulns/ignore-dialog";
import "@/i18n";
import { makeMe } from "@/test-me";

// The ignore dialog (plan 34-07, D-15, S8): a finding's ignore, from the row to the server and back.

const ENV = "e1";
const DAY_MS = 24 * 60 * 60 * 1000;

const finding: IgnoreFinding = {
  vulnId: "CVE-2026-0001",
  pkg: "openssl",
  repository: "docker.io/library/nginx",
  envId: ENV,
};

interface Sent {
  method: string;
  path: string;
  body?: Record<string, unknown>;
}

let sent: Sent[];
let client: QueryClient;
let me: ReturnType<typeof makeMe>;
let answer: (req: Request) => Response;
let onOpenChange: Mock<(open: boolean) => void>;

const created = (extra: Record<string, unknown> = {}) => ({
  id: "ig1",
  vulnId: "CVE-2026-0001",
  pkg: "openssl",
  repository: "docker.io/library/nginx",
  envId: ENV,
  scope: "environment",
  category: "accepted_risk",
  reason: "r",
  expiresAt: null,
  expired: false,
  createdBy: "admin",
  updatedBy: "admin",
  createdAt: new Date().toISOString(),
  updatedAt: new Date().toISOString(),
  ...extra,
});

beforeEach(() => {
  sent = [];
  onOpenChange = vi.fn<(open: boolean) => void>();
  me = makeMe({ envs: { [ENV]: "admin" } });
  answer = () => Response.json(created(), { status: 201 });
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  setCsrfToken(null);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      const body = await req
        .clone()
        .json()
        .catch(() => undefined);
      sent.push({ method: req.method, path, body });
      if (path === "/api/me") return Response.json(me);
      if (path === "/api/environments") {
        return Response.json({ items: [{ id: ENV, name: "prod", envType: "swarm" }] });
      }
      if (req.method !== "GET") return answer(req);
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  toast.dismiss();
  cleanup();
  vi.unstubAllGlobals();
  setCsrfToken(null);
});

const writes = () => sent.filter((s) => s.method !== "GET");

type Props = IgnoreDialogProps extends infer U
  ? U extends unknown
    ? Omit<U, "open" | "onOpenChange">
    : never
  : never;

async function mountDialog(props: Props) {
  render(
    <QueryClientProvider client={client}>
      <TooltipProvider>
        <IgnoreDialog {...props} open onOpenChange={onOpenChange} />
        <Toaster />
      </TooltipProvider>
    </QueryClientProvider>,
  );
  await act(async () => {});
}

async function mount(f: IgnoreFinding = finding) {
  await mountDialog({ mode: "finding", finding: f });
  await screen.findByRole("radio", { name: "This environment (prod)" });
}

const submitButton = () => screen.getByRole("button", { name: "Ignore finding" });

async function fill(category = "Accepted risk", reason = "Not reachable from outside") {
  fireEvent.click(screen.getByRole("radio", { name: new RegExp(`^${category}`) }));
  fireEvent.change(screen.getByLabelText("Reason"), { target: { value: reason } });
  await waitFor(() => expect((submitButton() as HTMLButtonElement).disabled).toBe(false));
}

describe("IgnoreDialog, from a finding", () => {
  it("is pre-filled from the finding, with no category and no reason, and cannot be sent yet", async () => {
    await mount();
    expect(screen.getByRole("dialog").textContent).toContain("Ignore CVE-2026-0001");
    expect(screen.getByRole("radio", { name: "This package (openssl)" })).toBeTruthy();
    expect(
      screen.getByRole("radio", { name: "This image (docker.io/library/nginx)" }),
    ).toBeTruthy();
    expect(screen.getByRole("radio", { name: "This environment (prod)" })).toBeTruthy();
    for (const name of ["Not affected", "Accepted risk", "Mitigated"]) {
      const radio = screen.getByRole("radio", { name: new RegExp(`^${name}`) });
      expect(radio.getAttribute("aria-checked")).toBe("false");
    }
    expect((screen.getByLabelText("Reason") as HTMLTextAreaElement).value).toBe("");
    await waitFor(() => expect((submitButton() as HTMLButtonElement).disabled).toBe(true));
    expect(writes()).toEqual([]);
  });

  it("posts the finding's values to the environment route, then toasts, closes and refreshes", async () => {
    await mount();
    const refresh = vi.spyOn(client, "invalidateQueries");
    await fill();
    const before = Date.now();
    fireEvent.click(submitButton());
    await waitFor(() => expect(writes()).toHaveLength(1));
    const post = writes()[0] as Sent;
    expect(post.method).toBe("POST");
    expect(post.path).toBe(`/api/env/${ENV}/vulns/ignores`);
    expect(post.body).toMatchObject({
      vulnId: "CVE-2026-0001",
      pkg: "openssl",
      repository: "docker.io/library/nginx",
      category: "accepted_risk",
      reason: "Not reachable from outside",
    });
    const expiry = new Date(post.body?.expiresAt as string).getTime();
    expect(Math.abs(expiry - (before + 90 * DAY_MS))).toBeLessThan(60_000);

    await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false));
    expect(await screen.findByText("Ignored CVE-2026-0001.")).toBeTruthy();
    const keys = refresh.mock.calls.map((c) => JSON.stringify(c[0]?.queryKey));
    expect(keys).toContain(JSON.stringify(["env", ENV, "vulns"]));
    expect(keys).toContain(JSON.stringify(["env", ENV, "images"]));
    expect(keys).toContain(JSON.stringify(["vulns", "findings"]));
  });

  it("keeps the dialog open with the server's refusal and the typed reason on a 409", async () => {
    answer = () =>
      Response.json(
        {
          status: 409,
          type: "ignore_exists",
          title: "Conflict",
          detail: "An identical ignore is already active.",
        },
        { status: 409 },
      );
    await mount();
    await fill("Mitigated", "A WAF blocks it");
    fireEvent.click(submitButton());
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toContain("TierPlan couldn't save this ignore. Try again.");
    expect(alert.textContent).toContain("An identical ignore is already active.");
    expect(onOpenChange).not.toHaveBeenCalledWith(false);
    expect((screen.getByLabelText("Reason") as HTMLTextAreaElement).value).toBe("A WAF blocks it");
    expect(screen.getByRole("radio", { name: /^Mitigated/ }).getAttribute("aria-checked")).toBe(
      "true",
    );
  });

  it("closes without sending when it is dismissed with Don't ignore", async () => {
    await mount();
    fireEvent.click(screen.getByRole("button", { name: "Don't ignore" }));
    expect(onOpenChange).toHaveBeenCalledWith(false);
    expect(writes()).toEqual([]);
  });
});

describe("IgnoreDialog, while it saves", () => {
  it("shows the pending state and sends one request for two presses", async () => {
    let release: (() => void) | undefined;
    const gate = new Promise<void>((resolve) => {
      release = resolve;
    });
    vi.mocked(fetch).mockImplementation(async (input: RequestInfo | URL) => {
      const req = input as Request;
      const path = new URL(req.url).pathname;
      const body = await req
        .clone()
        .json()
        .catch(() => undefined);
      sent.push({ method: req.method, path, body });
      if (path === "/api/me") return Response.json(me);
      if (path === "/api/environments") {
        return Response.json({ items: [{ id: ENV, name: "prod", envType: "swarm" }] });
      }
      if (req.method === "POST") {
        await gate;
        return Response.json(created(), { status: 201 });
      }
      return Response.json({}, { status: 404 });
    });
    await mount();
    await fill();
    fireEvent.click(submitButton());
    expect(await screen.findByText("Saving…")).toBeTruthy();
    const pendingButton = screen.getByRole("button", { name: /Saving/ }) as HTMLButtonElement;
    fireEvent.click(pendingButton);
    fireEvent.submit(pendingButton.closest("form") as HTMLFormElement);
    await act(async () => {
      release?.();
    });
    await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false));
    expect(writes()).toHaveLength(1);
  });
});

const stored = (extra: Partial<VulnIgnore> = {}): VulnIgnore =>
  created({ scope: "environment", ...extra }) as VulnIgnore;

describe("IgnoreDialog, the all-environments scope", () => {
  it("is unavailable without vulns.ignore_all, with the reason, and sends nothing for it", async () => {
    await mount();
    const all = screen.getByRole("radio", { name: /^All environments/ });
    await waitFor(() => expect((all as HTMLButtonElement).disabled).toBe(true));
    expect(
      await screen.findByText("Only an instance admin can do this to ignore in every environment."),
    ).toBeTruthy();
    expect(screen.queryByText(/This hides CVE-2026-0001 for/)).toBeNull();
  });

  it("posts to the all-environments route, with the wide-scope note, when it is held", async () => {
    me = makeMe({ instanceAdmin: true });
    await mount();
    const all = await screen.findByRole("radio", { name: "All environments" });
    await waitFor(() => expect((all as HTMLButtonElement).disabled).toBe(false));
    fireEvent.click(all);
    expect(
      screen.getByText(
        "This hides CVE-2026-0001 for this image's repository in every environment. It stays in the list under Show ignored.",
      ),
    ).toBeTruthy();
    await fill();
    fireEvent.click(submitButton());
    await waitFor(() => expect(writes()).toHaveLength(1));
    const post = writes()[0] as Sent;
    expect(post.path).toBe("/api/vulns/ignores");
    expect(post.body).toMatchObject({ vulnId: "CVE-2026-0001", category: "accepted_risk" });
    expect(post.body).not.toHaveProperty("envId");
  });

  it("says every image when All images is chosen", async () => {
    await mount();
    fireEvent.click(screen.getByRole("radio", { name: "All images" }));
    expect(
      screen.getByText(
        "This hides CVE-2026-0001 for every image in this environment. It stays in the list under Show ignored.",
      ),
    ).toBeTruthy();
  });

  it("sends an empty package and repository for Any package and All images", async () => {
    await mount();
    fireEvent.click(screen.getByRole("radio", { name: "Any package" }));
    fireEvent.click(screen.getByRole("radio", { name: "All images" }));
    await fill();
    fireEvent.click(submitButton());
    await waitFor(() => expect(writes()).toHaveLength(1));
    expect((writes()[0] as Sent).body).toMatchObject({ pkg: "", repository: "" });
  });
});

describe("IgnoreDialog, validation", () => {
  it("counts the reason, caps it at 500 and describes an empty one after a touch", async () => {
    await mount();
    const reason = screen.getByLabelText("Reason") as HTMLTextAreaElement;
    expect(reason.maxLength).toBe(500);
    expect(screen.getByText("0/500")).toBeTruthy();
    fireEvent.change(reason, { target: { value: "twelve chars" } });
    expect(screen.getByText("12/500")).toBeTruthy();
    fireEvent.change(reason, { target: { value: "" } });
    fireEvent.blur(reason);
    const message = await screen.findByText("Say why, in 1 to 500 characters.");
    expect(reason.getAttribute("aria-invalid")).toBe("true");
    expect(reason.getAttribute("aria-describedby")?.split(" ")).toContain(message.id);
    expect((submitButton() as HTMLButtonElement).disabled).toBe(true);
    // A reason of spaces is no reason.
    fireEvent.change(reason, { target: { value: "   " } });
    await waitFor(() => expect((submitButton() as HTMLButtonElement).disabled).toBe(true));
  });

  it("turns a line break in the reason into a space", async () => {
    await mount();
    const reason = screen.getByLabelText("Reason") as HTMLTextAreaElement;
    fireEvent.change(reason, { target: { value: "one\ntwo" } });
    expect(reason.value).toBe("one two");
  });

  it("describes a missing category once the reason has been touched", async () => {
    await mount();
    fireEvent.blur(screen.getByLabelText("Reason"));
    expect(await screen.findByText("Choose why.")).toBeTruthy();
  });
});

describe("IgnoreDialog, expiry", () => {
  beforeEach(() => {
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date(2026, 11, 9, 10, 0, 0));
  });
  afterEach(() => vi.useRealTimers());

  const day = (date: Date) =>
    new Intl.DateTimeFormat(undefined, { dateStyle: "medium" }).format(date);

  it("shows the date of each preset, 90 days chosen", async () => {
    await mount();
    expect(screen.getByRole("radio", { name: "90 days" }).getAttribute("aria-checked")).toBe(
      "true",
    );
    expect(screen.getByText(day(new Date(2027, 0, 8, 10)))).toBeTruthy();
    expect(screen.getByText(day(new Date(2027, 2, 9, 10)))).toBeTruthy();
  });

  it("sends 30 days, 90 days and never as the dates they mean", async () => {
    await mount();
    fireEvent.click(screen.getByRole("radio", { name: "30 days" }));
    await fill();
    fireEvent.click(submitButton());
    await waitFor(() => expect(writes()).toHaveLength(1));
    expect((writes()[0] as Sent).body?.expiresAt).toBe(new Date(2027, 0, 8, 10).toISOString());
    cleanup();
    sent = [];
    await mount();
    await fill();
    fireEvent.click(submitButton());
    await waitFor(() => expect(writes()).toHaveLength(1));
    expect((writes()[0] as Sent).body?.expiresAt).toBe(new Date(2027, 2, 9, 10).toISOString());
    cleanup();
    sent = [];
    await mount();
    fireEvent.click(screen.getByRole("radio", { name: "Never" }));
    await fill();
    fireEvent.click(submitButton());
    await waitFor(() => expect(writes()).toHaveLength(1));
    expect((writes()[0] as Sent).body?.expiresAt).toBeNull();
  });

  async function pickDay(label: string) {
    const row = screen.getByRole("radio", { name: "Until a date…" }).closest("div") as HTMLElement;
    fireEvent.click(within(row).getByRole("button"));
    const grid = await screen.findByRole("grid", { hidden: true });
    fireEvent.click(within(grid).getByText(label));
  }

  it("sends the end of a picked day, and a date that is not after today blocks the button", async () => {
    await mount();
    await fill();
    await pickDay("5");
    expect(await screen.findByText("Pick a date after today.")).toBeTruthy();
    expect((submitButton() as HTMLButtonElement).disabled).toBe(true);
    expect(screen.getByRole("radio", { name: "Until a date…" }).getAttribute("aria-checked")).toBe(
      "true",
    );
    await pickDay("9");
    expect(await screen.findByText("Pick a date after today.")).toBeTruthy();
    await pickDay("20");
    await waitFor(() => expect(screen.queryByText("Pick a date after today.")).toBeNull());
    await waitFor(() => expect((submitButton() as HTMLButtonElement).disabled).toBe(false));
    fireEvent.click(submitButton());
    await waitFor(() => expect(writes()).toHaveLength(1));
    expect((writes()[0] as Sent).body?.expiresAt).toBe(
      new Date(2026, 11, 20, 23, 59, 59, 999).toISOString(),
    );
  });

  it("stays disabled on Until a date until a date is picked", async () => {
    await mount();
    await fill();
    fireEvent.click(screen.getByRole("radio", { name: "Until a date…" }));
    await waitFor(() => expect((submitButton() as HTMLButtonElement).disabled).toBe(true));
  });
});

describe("IgnoreDialog, adding from a settings list", () => {
  it("takes the vulnerability ID, an optional package and repository, and posts to the environment", async () => {
    await mountDialog({ mode: "add", envId: ENV });
    const dialog = screen.getByRole("dialog");
    expect(dialog.textContent).toContain("Add an ignore");
    expect(screen.getByRole("button", { name: "Discard ignore" })).toBeTruthy();
    expect(screen.getByLabelText("Package (optional)")).toBeTruthy();
    const id = screen.getByLabelText("Vulnerability ID") as HTMLInputElement;
    fireEvent.change(id, { target: { value: "  CVE-2026-9999 " } });
    fireEvent.change(screen.getByLabelText("Package (optional)"), { target: { value: "zlib" } });
    fireEvent.click(screen.getByRole("radio", { name: /^Mitigated/ }));
    fireEvent.change(screen.getByLabelText("Reason"), { target: { value: "patched at the edge" } });
    const add = screen.getByRole("button", { name: "Add ignore" }) as HTMLButtonElement;
    await waitFor(() => expect(add.disabled).toBe(false));
    fireEvent.click(add);
    await waitFor(() => expect(writes()).toHaveLength(1));
    const post = writes()[0] as Sent;
    expect(post.path).toBe(`/api/env/${ENV}/vulns/ignores`);
    expect(post.body).toMatchObject({
      vulnId: "CVE-2026-9999",
      pkg: "zlib",
      repository: "",
      category: "mitigated",
    });
    await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false));
  });

  it("describes an empty vulnerability ID after a touch and keeps Add ignore disabled", async () => {
    await mountDialog({ mode: "add", envId: ENV });
    const id = screen.getByLabelText("Vulnerability ID");
    fireEvent.blur(id);
    const message = await screen.findByText("Enter a vulnerability ID.");
    expect(id.getAttribute("aria-describedby")?.split(" ")).toContain(message.id);
    fireEvent.click(screen.getByRole("radio", { name: /^Mitigated/ }));
    fireEvent.change(screen.getByLabelText("Reason"), { target: { value: "ok" } });
    await waitFor(() =>
      expect(
        (screen.getByRole("button", { name: "Add ignore" }) as HTMLButtonElement).disabled,
      ).toBe(true),
    );
  });

  it("posts to the all-environments route, with no environment choice, from that list", async () => {
    await mountDialog({ mode: "add" });
    expect(screen.queryByRole("radiogroup", { name: "Environments" })).toBeNull();
    expect(screen.queryByRole("radio", { name: /^All environments/ })).toBeNull();
    fireEvent.change(screen.getByLabelText("Vulnerability ID"), {
      target: { value: "CVE-2026-1" },
    });
    fireEvent.click(screen.getByRole("radio", { name: /^Not affected/ }));
    fireEvent.change(screen.getByLabelText("Reason"), { target: { value: "unused" } });
    const add = screen.getByRole("button", { name: "Add ignore" }) as HTMLButtonElement;
    await waitFor(() => expect(add.disabled).toBe(false));
    fireEvent.click(add);
    await waitFor(() => expect(writes()).toHaveLength(1));
    expect((writes()[0] as Sent).path).toBe("/api/vulns/ignores");
  });
});

describe("IgnoreDialog, editing", () => {
  const expiresAt = new Date(Date.now() + 40 * DAY_MS).toISOString();

  it("shows the scope read-only and sends the category, reason and expiry only", async () => {
    answer = () => Response.json(stored());
    await mountDialog({
      mode: "edit",
      ignore: stored({ reason: "first reason", category: "mitigated", expiresAt }),
    });
    const dialog = screen.getByRole("dialog");
    expect(dialog.textContent).toContain("Edit ignore for CVE-2026-0001");
    expect(dialog.textContent).toContain(
      "The scope can't change. Remove this ignore and add a new one.",
    );
    await waitFor(() => expect(dialog.textContent).toContain("docker.io/library/nginx · prod"));
    expect(screen.queryByRole("radio", { name: /^This package/ })).toBeNull();
    expect(screen.getByRole("button", { name: "Discard changes" })).toBeTruthy();
    expect((screen.getByLabelText("Reason") as HTMLTextAreaElement).value).toBe("first reason");
    expect(screen.getByRole("radio", { name: /^Mitigated/ }).getAttribute("aria-checked")).toBe(
      "true",
    );
    fireEvent.change(screen.getByLabelText("Reason"), { target: { value: "second reason" } });
    const save = screen.getByRole("button", { name: "Save ignore" }) as HTMLButtonElement;
    await waitFor(() => expect(save.disabled).toBe(false));
    fireEvent.click(save);
    await waitFor(() => expect(writes()).toHaveLength(1));
    const patch = writes()[0] as Sent;
    expect(patch.method).toBe("PATCH");
    expect(patch.path).toBe(`/api/env/${ENV}/vulns/ignores/ig1`);
    // The date the ignore had is sent as it was, not moved to the end of its day.
    expect(patch.body).toEqual({ category: "mitigated", reason: "second reason", expiresAt });
    await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false));
  });

  it("changes an ignore of every environment through its own route, and can make it never expire", async () => {
    answer = () => Response.json(stored({ envId: null, scope: "all" }));
    await mountDialog({
      mode: "edit",
      ignore: stored({ envId: null, scope: "all", repository: "", pkg: "", expiresAt }),
    });
    const dialog = screen.getByRole("dialog");
    expect(dialog.textContent).toContain("Any package");
    expect(dialog.textContent).toContain("All images · All environments");
    fireEvent.click(screen.getByRole("radio", { name: "Never" }));
    const save = screen.getByRole("button", { name: "Save ignore" }) as HTMLButtonElement;
    await waitFor(() => expect(save.disabled).toBe(false));
    fireEvent.click(save);
    await waitFor(() => expect(writes()).toHaveLength(1));
    const patch = writes()[0] as Sent;
    expect(patch.path).toBe("/api/vulns/ignores/ig1");
    expect(patch.body).toMatchObject({ expiresAt: null });
  });

  it("asks for a new date when the ignore has already expired", async () => {
    await mountDialog({
      mode: "edit",
      ignore: stored({
        expired: true,
        expiresAt: new Date(Date.now() - 2 * DAY_MS).toISOString(),
      }),
    });
    expect(await screen.findByText("Pick a date after today.")).toBeTruthy();
    expect(
      (screen.getByRole("button", { name: "Save ignore" }) as HTMLButtonElement).disabled,
    ).toBe(true);
  });
});
