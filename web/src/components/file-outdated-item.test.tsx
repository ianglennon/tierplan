// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  Outlet,
  RouterProvider,
} from "@tanstack/react-router";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";

import { FileOutdatedItem } from "@/components/file-outdated-item";
import { ItemGroup } from "@/components/ui/item";
import "@/i18n";

// The bell's entry about a compose or stack file that names an older or another TierPlan (SELF-07;
// D-30; the UI spec of phase 53, section 4). The sentences are the UI spec's, written out in full.

type File = Parameters<typeof FileOutdatedItem>[0]["file"];

const older = (kind: File["kind"], named = "0.5.0"): File => ({ kind, state: "older", named });
const otherImage = (kind: File["kind"]): File => ({ kind, state: "other_image", named: "" });

const NEWER_DATABASE = "an older TierPlan won't start on a database that a newer one has changed.";

let closed: boolean[] = [];
let router: ReturnType<typeof makeRouter>;

function makeRouter(file: File) {
  const root = createRootRoute({
    component: () => (
      <>
        <ItemGroup>
          <FileOutdatedItem file={file} close={(sameTab) => closed.push(sameTab)} />
        </ItemGroup>
        <p>ready</p>
        <Outlet />
      </>
    ),
  });
  const page = (path: string) =>
    createRoute({ getParentRoute: () => root, path, component: () => null });
  return createRouter({
    routeTree: root.addChildren([page("/"), page("/settings/about")]),
    history: createMemoryHistory({ initialEntries: ["/"] }),
  });
}

afterEach(() => {
  cleanup();
  closed = [];
});

const shown = () => document.querySelector<HTMLElement>('[data-warning="file_outdated"]');

async function renderEntry(file: File) {
  router = makeRouter(file);
  render(<RouterProvider router={router} />);
  await screen.findByText("ready");
  return shown() as HTMLElement;
}

const title = (entry: HTMLElement) => entry.querySelector<HTMLElement>("[data-slot=item-title]");
const body = (entry: HTMLElement) =>
  entry.querySelector<HTMLElement>("[data-slot=item-description]");
const link = (entry: HTMLElement) => within(entry).getByRole("link");

describe("FileOutdatedItem", () => {
  it.each([
    {
      case: "a compose file with an older version",
      file: older("compose"),
      title: "Your compose file named TierPlan v0.5.0",
      body: `That was when it was last applied. Change it before you apply it again: ${NEWER_DATABASE}`,
    },
    {
      case: "a stack file with an older version",
      file: older("stack"),
      title: "Your stack file named TierPlan v0.5.0",
      body: `That was when it was last applied. Change it before you deploy it again: ${NEWER_DATABASE}`,
    },
    {
      case: "a compose file with another image",
      file: otherImage("compose"),
      title: "Your compose file named another image",
      body: `That was when it was last applied. Check it before you apply it again: ${NEWER_DATABASE}`,
    },
    {
      case: "a stack file with another image",
      file: otherImage("stack"),
      title: "Your stack file named another image",
      body: `That was when it was last applied. Check it before you deploy it again: ${NEWER_DATABASE}`,
    },
  ])("tells of $case", async (want) => {
    const entry = await renderEntry(want.file);
    expect(entry.getAttribute("role")).toBe("listitem");
    expect(title(entry)?.textContent).toBe(want.title);
    expect(body(entry)?.textContent).toBe(want.body);
    const icon = entry.querySelector("[data-slot=item-media] svg");
    expect(icon?.getAttribute("class")).toContain("lucide-file-warning");
    expect(icon?.getAttribute("class")).toContain("text-status-warning-text");
    expect(icon?.getAttribute("aria-hidden")).toBe("true");
  });

  it("has one link to the file's section in About, and no button", async () => {
    const entry = await renderEntry(older("compose"));
    expect(within(entry).getAllByRole("link")).toHaveLength(1);
    expect(link(entry).textContent).toBe("View in About");
    expect(link(entry).getAttribute("href")).toBe("/settings/about#file-version");
    expect(within(entry).queryAllByRole("button")).toHaveLength(0);
    for (const name of ["max-md:inline-flex", "max-md:min-h-11", "max-md:items-center"]) {
      expect(link(entry).classList.contains(name)).toBe(true);
    }
  });

  it("closes the popover when the link is followed", async () => {
    const entry = await renderEntry(older("stack"));
    fireEvent.click(link(entry));
    await waitFor(() => expect(router.state.location.pathname).toBe("/settings/about"));
    expect(router.state.location.hash).toBe("file-version");
    expect(closed).toEqual([true]);
  });

  it("closes it without taking the focus along when About opens in another tab", async () => {
    const entry = await renderEntry(older("stack"));
    fireEvent.click(link(entry), { ctrlKey: true });
    expect(closed).toEqual([false]);
  });

  it("wraps a long named version and never cuts it off", async () => {
    const named = `0.5.0-rc.${"1".repeat(246)}`;
    expect(named).toHaveLength(255);
    const entry = await renderEntry(older("compose", named));
    expect(title(entry)?.textContent).toBe(`Your compose file named TierPlan v${named}`);
    for (const el of [title(entry), body(entry)]) {
      expect(el?.classList.contains("wrap-anywhere")).toBe(true);
      expect(el?.classList.contains("line-clamp-none")).toBe(true);
      expect(el?.classList.contains("truncate")).toBe(false);
    }
  });

  it.each([
    ["a state the page does not know", { kind: "compose", state: "gone", named: "0.5.0" }],
    ["a kind the page does not know", { kind: "helm", state: "older", named: "0.5.0" }],
    ["a name every object has", { kind: "toString", state: "toString", named: "" }],
  ])("draws nothing for %s", async (_name, file) => {
    await renderEntry(file as unknown as File);
    expect(shown()).toBeNull();
  });
});
