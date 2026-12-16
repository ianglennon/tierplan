// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { useState } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { environmentsQuery } from "@/api/environments";
import { TokenEnvPicker } from "@/features/account/token-env-picker";
import "@/i18n";

type Env = { id: string; name: string };

let environments: Env[];
let status: number;
let lists: number;
// When set, the list does not answer until it is called.
let hold: Promise<void> | null;
let client: QueryClient;

const THREE: Env[] = [
  { id: "env-a", name: "Alpha" },
  { id: "env-b", name: "Bravo" },
  { id: "env-c", name: "Charlie" },
];

beforeEach(() => {
  environments = THREE;
  status = 200;
  lists = 0;
  hold = null;
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      if (new URL(req.url).pathname !== "/api/environments") {
        return Response.json({}, { status: 404 });
      }
      lists += 1;
      if (hold) await hold;
      if (status !== 200) return Response.json({}, { status });
      return Response.json({ items: environments });
    }),
  );
});

afterEach(() => {
  cleanup();
  client.clear();
  vi.unstubAllGlobals();
});

// Harness holds the ticks the way the form does.
function Harness({ initial = [] }: { initial?: string[] }) {
  const [ids, setIds] = useState<string[]>(initial);
  return <TokenEnvPicker value={ids} onChange={setIds} />;
}

function renderPicker(initial: string[] = []) {
  return render(
    <QueryClientProvider client={client}>
      <Harness initial={initial} />
    </QueryClientProvider>,
  );
}

const counter = () => screen.getByText(/^\d+ selected$/);
const box = () => screen.getByRole("group", { name: "Environments this token can use" });

describe("the counter, Select all and Clear (UC-41-17, UC-41-20)", () => {
  it("counts the ticks, ticks every row for Select all and unticks them for Clear", async () => {
    renderPicker();
    fireEvent.click(await screen.findByRole("checkbox", { name: "Alpha" }));
    expect(counter().textContent).toBe("1 selected");
    expect(screen.getByRole("checkbox", { name: "Alpha" }).getAttribute("aria-checked")).toBe(
      "true",
    );

    fireEvent.click(screen.getByRole("button", { name: "Select all environments" }));
    expect(counter().textContent).toBe("3 selected");
    for (const name of ["Alpha", "Bravo", "Charlie"]) {
      expect(screen.getByRole("checkbox", { name }).getAttribute("aria-checked")).toBe("true");
    }

    fireEvent.click(screen.getByRole("button", { name: "Clear the selection" }));
    expect(counter().textContent).toBe("0 selected");
    for (const name of ["Alpha", "Bravo", "Charlie"]) {
      expect(screen.getByRole("checkbox", { name }).getAttribute("aria-checked")).toBe("false");
    }
  });

  it("starts at 0 selected, with the rows in the order the query gave them", async () => {
    renderPicker();
    await screen.findByRole("checkbox", { name: "Alpha" });
    expect(counter().textContent).toBe("0 selected");
    expect(within(box()).getAllByRole("checkbox")).toHaveLength(3);
    const names = within(box())
      .getAllByRole("checkbox")
      .map((c) => c.getAttribute("aria-labelledby"))
      .map((id) => document.getElementById(id ?? "")?.textContent);
    expect(names).toEqual(["Alpha", "Bravo", "Charlie"]);
  });

  it("is still a checklist with one environment", async () => {
    environments = [{ id: "env-a", name: "Alpha" }];
    renderPicker();
    const only = await screen.findByRole("checkbox", { name: "Alpha" });
    expect(counter().textContent).toBe("0 selected");
    fireEvent.click(only);
    expect(counter().textContent).toBe("1 selected");
  });
});

describe("loading and a failed load (UC-41-15, UC-41-16)", () => {
  it("shows three skeleton rows and status text while the list loads", async () => {
    let release: () => void = () => {};
    hold = new Promise<void>((resolve) => {
      release = resolve;
    });
    renderPicker();
    expect(await screen.findByRole("status")).toBeTruthy();
    expect(box().querySelectorAll('[data-slot="skeleton"]')).toHaveLength(3);
    expect(box().getAttribute("aria-busy")).toBe("true");
    expect(within(box()).queryAllByRole("checkbox")).toHaveLength(0);

    await act(async () => release());
    await screen.findByRole("checkbox", { name: "Alpha" });
    expect(screen.queryByRole("status")).toBeNull();
  });

  it("shows the alert with Retry where the box is, and Retry reads the list again", async () => {
    status = 500;
    renderPicker();
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toContain("Couldn't load your environments.");
    expect(box().contains(alert)).toBe(true);
    expect(within(box()).queryAllByRole("checkbox")).toHaveLength(0);
    const before = lists;

    status = 200;
    fireEvent.click(within(alert).getByRole("button", { name: "Retry" }));
    await screen.findByRole("checkbox", { name: "Alpha" });
    expect(lists).toBeGreaterThan(before);
    expect(screen.queryByRole("alert")).toBeNull();
  });
});

describe("a refetch that drops an environment (UC-41-18, T-41-54)", () => {
  it("removes the tick for an environment no longer listed and updates the counter", async () => {
    renderPicker(["env-a", "env-b"]);
    await screen.findByRole("checkbox", { name: "Bravo" });
    expect(counter().textContent).toBe("2 selected");

    environments = [
      { id: "env-b", name: "Bravo" },
      { id: "env-c", name: "Charlie" },
    ];
    await act(async () => {
      await client.invalidateQueries({ queryKey: environmentsQuery.queryKey });
    });

    await waitFor(() => expect(screen.queryByRole("checkbox", { name: "Alpha" })).toBeNull());
    expect(counter().textContent).toBe("1 selected");
    expect(screen.getByRole("checkbox", { name: "Bravo" }).getAttribute("aria-checked")).toBe(
      "true",
    );
  });

  it("drops a tick the list never had, and offers only what the query listed", async () => {
    renderPicker(["env-secret"]);
    await screen.findByRole("checkbox", { name: "Alpha" });
    expect(counter().textContent).toBe("0 selected");
    expect(within(box()).getAllByRole("checkbox")).toHaveLength(3);
    expect(document.body.textContent).not.toContain("env-secret");
  });

  it("keeps the ticks when the list could not be read", async () => {
    status = 500;
    renderPicker(["env-a"]);
    await screen.findByRole("alert");
    expect(counter().textContent).toBe("1 selected");
  });
});

describe("the box (UC-41-19)", () => {
  it("scrolls inside a 192px box, with the counter and both buttons above it", async () => {
    renderPicker();
    await screen.findByRole("checkbox", { name: "Alpha" });
    expect(box().className).toMatch(/\bmax-h-48\b/);
    expect(box().className).toMatch(/\boverflow-y-auto\b/);
    expect(box().contains(counter())).toBe(false);
    expect(box().contains(screen.getByRole("button", { name: "Select all environments" }))).toBe(
      false,
    );
    expect(box().contains(screen.getByRole("button", { name: "Clear the selection" }))).toBe(false);
  });

  it("truncates a long name in its row instead of widening it", async () => {
    environments = [{ id: "env-long", name: "x".repeat(64) }];
    renderPicker();
    const label = await screen.findByText("x".repeat(64));
    expect(label.className).toMatch(/\btruncate\b/);
    expect(label.className).toMatch(/\bmin-w-0\b/);
  });
});
