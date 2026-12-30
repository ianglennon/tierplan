// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { EditorView } from "@codemirror/view";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { StackOwnedState } from "@/features/service-editor/stack-owned-state";
import { renderSpec, SPEC_FORMAT_KEY } from "@/features/spec-editor/spec-format";
import "@/i18n";
import { TestRouter } from "@/test-router";
import { editSpec, SERVICE_ENV, SERVICE_ID } from "@/test-service";

// A service a stack owns is changed through the stack, so its edit page is this read-only state
// (plan 06-19, D-05, UI-SPEC "Service editor").

// Whether the stack the server's answers name is the one TierPlan runs in.
let ownStack = false;

beforeEach(() => {
  ownStack = false;
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) =>
      new URL(req.url).pathname === `/api/env/${SERVICE_ENV}/stacks/stk-1`
        ? Response.json({ id: "stk-1", name: "shop", target: "swarm", own: ownStack })
        : Response.json({}, { status: 404 }),
    ),
  );
});

afterEach(() => {
  cleanup();
  localStorage.clear();
  vi.unstubAllGlobals();
});

function renderState(tierplanStackId?: string) {
  return render(
    <QueryClientProvider
      client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}
    >
      <TestRouter>
        <StackOwnedState
          envId={SERVICE_ENV}
          serviceId={SERVICE_ID}
          name="api"
          stack="shop"
          tierplanStackId={tierplanStackId}
          spec={editSpec()}
        />
      </TestRouter>
    </QueryClientProvider>,
  );
}

describe("StackOwnedState", () => {
  it("says the service is managed by its stack, and where to change it", () => {
    renderState();
    expect(screen.getByRole("heading", { name: "api is managed by stack shop" })).toBeTruthy();
    expect(
      screen.getByText(
        "Change its settings through the stack so the next deploy doesn't overwrite them.",
      ),
    ).toBeTruthy();
  });

  it("sends a neighbour in the stack TierPlan runs in to the person's own file", async () => {
    ownStack = true;
    renderState("stk-1");
    expect(
      await screen.findByText(
        "TierPlan runs in this stack, so it isn't deployed from here. Change this service in your own file and deploy that yourself.",
      ),
    ).toBeTruthy();
    expect(screen.queryByText(/through the stack/)).toBeNull();
    expect(screen.getByRole("link", { name: "Open stack" })).toBeTruthy();
  });

  it("goes back to the service", () => {
    renderState();
    const back = screen.getByRole("link", { name: "Back to api" });
    expect(back.getAttribute("href")).toBe(`/env/${SERVICE_ENV}/services/${SERVICE_ID}`);
  });

  it("offers Open stack beside Back to {name} when TierPlan manages the stack", () => {
    renderState("stk-1");
    const open = screen.getByRole("link", { name: "Open stack" });
    expect(open.getAttribute("href")).toBe(`/env/${SERVICE_ENV}/stacks/stk-1`);
    // The accent button is the stack; going back stays the outline one.
    expect(open.getAttribute("data-variant")).toBe("default");
    expect(screen.getByRole("link", { name: "Back to api" }).getAttribute("data-variant")).toBe(
      "outline",
    );
    expect(screen.getByRole("heading", { name: "api is managed by stack shop" })).toBeTruthy();
  });

  it("offers no Open stack for a stack TierPlan does not manage", () => {
    renderState();
    expect(screen.queryByRole("link", { name: "Open stack" })).toBeNull();
    expect(screen.getByRole("link", { name: "Back to api" })).toBeTruthy();
  });

  it("shows the spec read-only, hidden values as the server sent them", async () => {
    renderState();
    const box = await screen.findByRole("textbox", { name: "Service spec, YAML" });
    expect(box.getAttribute("aria-readonly")).toBe("true");
    const dom = document.querySelector<HTMLElement>(".cm-editor");
    const view = dom ? EditorView.findFromDOM(dom) : null;
    expect(view?.state.doc.toString()).toBe(renderSpec(editSpec(), "yaml"));
    expect(view?.state.doc.toString()).toContain("DB_PASSWORD=<hidden>");
  });

  it("shows the spec in the format the person chose", async () => {
    localStorage.setItem(SPEC_FORMAT_KEY, "json");
    renderState();
    await screen.findByRole("textbox", { name: "Service spec, JSON" });
  });

  it("offers nothing to edit or review", async () => {
    renderState();
    await screen.findByRole("textbox", { name: "Service spec, YAML" });
    expect(screen.queryByRole("button", { name: "Review changes" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Discard edits" })).toBeNull();
  });
});
