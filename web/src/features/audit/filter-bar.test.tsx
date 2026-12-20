// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import "@/i18n";
import { makeMe } from "@/test-me";
import { FilterBar, hasFilters } from "./filter-bar";
import type { AuditSearch } from "./filters";

const BULK = "018f0000-0000-7000-8000-000000000001";

let client: QueryClient;
let actors: Array<Record<string, unknown>> = [];

beforeEach(() => {
  setCsrfToken(null);
  actors = [];
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      if (path === "/api/me") return Response.json(makeMe({ instanceAdmin: true }));
      if (path === "/api/audit/actors") return Response.json(actors);
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  client.clear();
});

function mount(search: AuditSearch) {
  const onChange = vi.fn();
  const onClear = vi.fn();
  render(
    <QueryClientProvider client={client}>
      <FilterBar search={search} onChange={onChange} onClear={onClear} />
    </QueryClientProvider>,
  );
  return { onChange, onClear };
}

describe("FilterBar bulk chip", () => {
  it("shows no chip without a bulk filter", () => {
    mount({ range: "24h" });
    expect(screen.queryByText(/Bulk operation/)).toBeNull();
    expect(screen.queryByRole("button", { name: "Remove bulk filter" })).toBeNull();
  });

  it("shows 'Bulk operation' with the first 8 characters of the ID, and removing it clears only the bulk", () => {
    const { onChange } = mount({ range: "24h", bulk: BULK });
    expect(screen.getByText("Bulk operation 018f0000")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Remove bulk filter" }));
    expect(onChange).toHaveBeenCalledWith({ bulk: undefined });
  });

  it("counts a bulk filter as something Clear filters can clear", () => {
    const { onClear } = mount({ range: "24h", bulk: BULK });
    const clear = screen.getByRole("button", { name: "Clear filters" }) as HTMLButtonElement;
    expect(clear.disabled).toBe(false);
    fireEvent.click(clear);
    expect(onClear).toHaveBeenCalled();
  });
});

async function chooseCategory(option: string) {
  fireEvent.keyDown(screen.getByRole("combobox", { name: /^Category/ }), { key: "Enter" });
  fireEvent.click(await screen.findByRole("option", { name: option }));
}

describe("FilterBar category", () => {
  it("puts Category between Action and Time range, named by its label and its value", async () => {
    mount({ range: "24h" });
    const category = await screen.findByRole("combobox", { name: /^Category/ });
    expect(category.textContent).toBe("All categories");
    const range = screen.getByRole("combobox", { name: /^Time range/ });
    expect(category.compareDocumentPosition(range) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    const action = screen.getByRole("button", { name: /Action/ });
    expect(
      action.compareDocumentPosition(category) & Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
    const user = screen.getByRole("button", { name: /user/i });
    expect(user.compareDocumentPosition(action) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it("reads 'Category Security' when the tag is set", async () => {
    mount({ range: "24h", tag: "security" });
    const trigger = await screen.findByRole("combobox", { name: /^Category/ });
    expect(trigger.textContent).toBe("Security");
    // The name is the label and the value: aria-labelledby names the label and the trigger itself,
    // as the Time range select does, so a browser reads "Category Security".
    const [labelId, valueId] = (trigger.getAttribute("aria-labelledby") ?? "").split(" ");
    expect(document.getElementById(labelId ?? "")?.textContent).toBe("Category");
    expect(valueId).toBe(trigger.id);
  });

  it("sets the tag when Security is chosen and removes it when All categories is", async () => {
    const first = mount({ range: "24h" });
    await chooseCategory("Security");
    expect(first.onChange).toHaveBeenCalledWith({ tag: "security" });
    cleanup();
    const second = mount({ range: "24h", tag: "security" });
    await chooseCategory("All categories");
    expect(second.onChange).toHaveBeenCalledWith({ tag: undefined });
  });

  it("counts a tag as something Clear filters can clear, on its own", () => {
    expect(hasFilters({ range: "24h", tag: "security" })).toBe(true);
    expect(hasFilters({ range: "24h" })).toBe(false);
    const { onClear } = mount({ range: "24h", tag: "security" });
    const clear = screen.getByRole("button", { name: "Clear filters" }) as HTMLButtonElement;
    expect(clear.disabled).toBe(false);
    fireEvent.click(clear);
    expect(onClear).toHaveBeenCalled();
  });

  it("makes the trigger 44px high under 768px and 176px wide", async () => {
    mount({ range: "24h" });
    const trigger = await screen.findByRole("combobox", { name: /^Category/ });
    expect(trigger.className).toContain("max-md:h-11");
    expect(trigger.className).toContain("w-44");
  });
});

describe("FilterBar user list and service accounts", () => {
  it("shows the badge on a service account's list entry only, and the trigger shows the name alone once chosen", async () => {
    actors = [
      { name: "bob", deleted: false, service: false },
      { name: "deploy-bot", deleted: false, service: true },
    ];
    const { onChange } = mount({ range: "24h" });
    fireEvent.click(await screen.findByRole("button", { name: /Any user/ }));
    const bot = await screen.findByRole("button", { name: "deploy-bot Service account" });
    expect(within(bot).getByText("Service account")).toBeTruthy();
    const bob = screen.getByRole("button", { name: "bob" });
    expect(within(bob).queryByText("Service account")).toBeNull();
    fireEvent.click(bot);
    expect(onChange).toHaveBeenCalledWith({ user: "deploy-bot" });
  });

  it("keeps the trigger to the name with no badge", async () => {
    actors = [{ name: "deploy-bot", deleted: false, service: true }];
    mount({ range: "24h", user: "deploy-bot" });
    const trigger = await screen.findByRole("button", { name: /deploy-bot/ });
    expect(within(trigger).queryByText("Service account")).toBeNull();
  });
});
