// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { muteSegment } from "@/api/vuln-mutes";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { TooltipProvider } from "@/components/ui/tooltip";
import { MutedMarker, MuteItem } from "@/features/vulns/mute-item";
import "@/i18n";
import { makeMe } from "@/test-me";

// Muting alerts from a row menu (plan 34-08, D-16, S9): at once, with no dialog, undone from the toast,
// and it never touches the summary or the image list.

const toasts = vi.hoisted(() => ({
  success: vi.fn<(m: string) => void>(),
  error: vi.fn<(m: string) => void>(),
  withAction: vi.fn<(m: string, label: string, onClick: () => void) => void>(),
  info: vi.fn<(m: string, ms?: number) => void>(),
}));
vi.mock("@/lib/toast", () => ({
  toastSuccess: toasts.success,
  toastError: toasts.error,
  toastSuccessWithAction: toasts.withAction,
  toastInfo: toasts.info,
}));

const ENV = "e1";
const REPO = "docker.io/library/nginx";
const MUTE_PATH = `/api/env/${ENV}/vulns/alerts/mutes/docker.io%2Flibrary%2Fnginx`;

interface Sent {
  method: string;
  path: string;
  body: string;
}
let sent: Sent[];
let me: ReturnType<typeof makeMe>;
let client: QueryClient;
let answer: (req: Request) => Response;
let invalidated: unknown[][];

beforeEach(() => {
  sent = [];
  invalidated = [];
  me = makeMe({ envs: { [ENV]: "admin" } });
  answer = (req) =>
    Response.json(
      { repository: REPO, muted: req.method === "PUT", changed: true },
      { status: 200 },
    );
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const invalidate = client.invalidateQueries.bind(client);
  client.invalidateQueries = ((filters?: { queryKey?: unknown[] }) => {
    if (filters?.queryKey) invalidated.push([...filters.queryKey]);
    return invalidate(filters as never);
  }) as typeof client.invalidateQueries;
  setCsrfToken(null);
  for (const m of Object.values(toasts)) m.mockClear();
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      if (path === "/api/me") return Response.json(me);
      if (path === "/api/environments") {
        return Response.json({ items: [{ id: ENV, name: "Prod", envType: "swarm" }] });
      }
      if (path.includes("/vulns/alerts/mutes/")) {
        sent.push({ method: req.method, path, body: await req.text() });
        return answer(req);
      }
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  setCsrfToken(null);
});

function menu(props: { repository?: string; muted?: boolean; open?: boolean } = {}) {
  return (
    <QueryClientProvider client={client}>
      <TooltipProvider>
        <DropdownMenu open={props.open}>
          <DropdownMenuTrigger>menu</DropdownMenuTrigger>
          <DropdownMenuContent>
            <MuteItem
              envId={ENV}
              repository={props.repository ?? REPO}
              muted={props.muted ?? false}
            />
          </DropdownMenuContent>
        </DropdownMenu>
      </TooltipProvider>
    </QueryClientProvider>
  );
}

describe("MuteItem", () => {
  it("is not drawn without vulns.ignore", async () => {
    me = makeMe({ envs: { [ENV]: "operator" } });
    render(menu({ open: true }));
    await waitFor(() => expect(client.getQueryData(["me"])).toBeTruthy());
    expect(screen.queryByRole("menuitem", { name: /mute alerts/i })).toBeNull();
    expect(sent).toHaveLength(0);
  });

  it("mutes at once with the repository escaped, toasts, and Undo mute sends the DELETE", async () => {
    // A real menu: it closes on the press, so the toast must come from the mutation and not the item.
    render(menu());
    fireEvent.pointerDown(screen.getByText("menu"), { button: 0, ctrlKey: false });
    const item = await screen.findByRole("menuitem", { name: "Mute alerts" });
    fireEvent.click(item);

    await waitFor(() => expect(toasts.withAction).toHaveBeenCalledTimes(1));
    expect(sent).toHaveLength(1);
    expect(sent[0]).toMatchObject({ method: "PUT", path: MUTE_PATH, body: "" });
    // No dialog was opened.
    expect(screen.queryByRole("alertdialog")).toBeNull();
    expect(screen.queryByRole("dialog")).toBeNull();
    const [message, label, undo] = toasts.withAction.mock.calls[0] ?? [];
    expect(message).toBe(`Alerts muted for ${REPO}.`);
    expect(label).toBe("Undo mute");

    undo?.();
    await waitFor(() => expect(sent).toHaveLength(2));
    expect(sent[1]).toMatchObject({ method: "DELETE", path: MUTE_PATH });
    await waitFor(() => expect(toasts.success).toHaveBeenCalledWith(`Alerts on for ${REPO}.`));
  });

  it("reads Unmute alerts for a muted row and sends DELETE", async () => {
    render(menu({ open: true, muted: true }));
    const item = await screen.findByRole("menuitem", { name: "Unmute alerts" });
    expect(screen.queryByRole("menuitem", { name: "Mute alerts" })).toBeNull();
    fireEvent.click(item);

    await waitFor(() => expect(sent).toHaveLength(1));
    expect(sent[0]).toMatchObject({ method: "DELETE", path: MUTE_PATH });
    await waitFor(() => expect(toasts.success).toHaveBeenCalledWith(`Alerts on for ${REPO}.`));
    expect(toasts.withAction).not.toHaveBeenCalled();
  });

  it("names an image with no name by the dash segment", async () => {
    expect(muteSegment("")).toBe("-");
    expect(muteSegment(REPO)).toBe(REPO);
    render(menu({ open: true, repository: "" }));
    fireEvent.click(await screen.findByRole("menuitem", { name: "Mute alerts" }));
    await waitFor(() => expect(sent).toHaveLength(1));
    expect(sent[0]).toMatchObject({ method: "PUT", path: `/api/env/${ENV}/vulns/alerts/mutes/-` });
    await waitFor(() =>
      expect(toasts.withAction.mock.calls[0]?.[0]).toBe("Alerts muted for an image with no name."),
    );
  });

  it("toasts the failure on a 500, offers no Undo and refreshes nothing", async () => {
    answer = () => Response.json({ title: "boom", status: 500 }, { status: 500 });
    render(menu({ open: true }));
    fireEvent.click(await screen.findByRole("menuitem", { name: "Mute alerts" }));

    await waitFor(() =>
      expect(toasts.error).toHaveBeenCalledWith("TierPlan couldn't change the mute. Try again."),
    );
    expect(toasts.withAction).not.toHaveBeenCalled();
    // The flag is the server's, read from the findings; a failed mute never reads them again, so the
    // row keeps showing what the server last said.
    expect(invalidated).toHaveLength(0);
  });

  it("refreshes the findings and the mutes and never the summary or the image list", async () => {
    const summary = ["env", ENV, "vulns", "summary"];
    const images = ["env", ENV, "images", "list"];
    client.setQueryData(summary, { ok: true });
    client.setQueryData(images, { ok: true });
    client.setQueryData(["vulns", "findings", "x"], { ok: true });
    client.setQueryData(["env", ENV, "vulns", "mutes"], []);
    render(menu({ open: true }));
    fireEvent.click(await screen.findByRole("menuitem", { name: "Mute alerts" }));

    await waitFor(() => expect(toasts.withAction).toHaveBeenCalled());
    expect(invalidated).toContainEqual(["vulns", "findings"]);
    expect(invalidated).toContainEqual(["env", ENV, "vulns", "mutes"]);
    expect(client.getQueryState(["vulns", "findings", "x"])?.isInvalidated).toBe(true);
    expect(client.getQueryState(["env", ENV, "vulns", "mutes"])?.isInvalidated).toBe(true);
    expect(client.getQueryState(summary)?.isInvalidated).toBe(false);
    expect(client.getQueryState(images)?.isInvalidated).toBe(false);
  });

  it("is disabled while the request is in flight and sends once", async () => {
    let release: (() => void) | undefined;
    const held = new Promise<void>((resolve) => {
      release = resolve;
    });
    const inner = vi.mocked(globalThis.fetch);
    vi.stubGlobal(
      "fetch",
      vi.fn(async (req: Request) => {
        if (new URL(req.url).pathname.includes("/vulns/alerts/mutes/")) await held;
        return inner(req);
      }),
    );
    render(menu({ open: true }));
    const item = await screen.findByRole("menuitem", { name: "Mute alerts" });
    fireEvent.click(item);

    await waitFor(() => expect(item.getAttribute("aria-busy")).toBe("true"));
    expect(item.hasAttribute("data-disabled")).toBe(true);
    fireEvent.click(item);
    release?.();
    await waitFor(() => expect(toasts.withAction).toHaveBeenCalled());
    expect(sent).toHaveLength(1);
  });
});

describe("MutedMarker", () => {
  it("is the word Muted with a bell-off icon that is hidden from the accessible name", () => {
    const { container } = render(
      <TooltipProvider>
        <MutedMarker />
      </TooltipProvider>,
    );
    expect(screen.getByText("Muted")).toBeTruthy();
    expect(container.querySelector("svg")?.getAttribute("aria-hidden")).toBe("true");
  });

  it("explains itself on hover without saying the findings are hidden", async () => {
    render(
      <TooltipProvider>
        <MutedMarker />
      </TooltipProvider>,
    );
    fireEvent.pointerMove(screen.getByText("Muted"));
    fireEvent.focus(screen.getByText("Muted"));
    const tips = await screen.findAllByText(
      "Alerts are muted for this image. Badges still show its findings.",
    );
    expect(tips.length).toBeGreaterThan(0);
  });
});
