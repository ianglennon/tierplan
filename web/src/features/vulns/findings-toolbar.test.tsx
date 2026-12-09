// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { useState } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import type { VulnFindings } from "@/api/vuln-findings";
import { TooltipProvider } from "@/components/ui/tooltip";
import { SEARCH_DEBOUNCE_MS } from "@/features/containers/container-list";
import {
  applyFindingsPatch,
  type FindingsSearch,
  type FindingsSearchPatch,
  findingsSearchSchema,
} from "@/features/vulns/findings-search";
import type { FindingsChangeOptions } from "@/features/vulns/findings-toolbar";
import { VulnerabilitiesPage } from "@/features/vulns/vulnerabilities-page";
import "@/i18n";
import { makeMe } from "@/test-me";
import { TestRouter } from "@/test-router";
import { vulnFindings } from "@/test-vulns";

const flags = vi.hoisted(() => ({ mobile: false }));
vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => flags.mobile }));

// Four environments; the user may read the images of the first three.
const ENVIRONMENTS = [
  { id: "e1", name: "Prod", envType: "swarm" },
  { id: "e2", name: "Staging", envType: "standalone" },
  { id: "e3", name: "Lab", envType: "standalone" },
  { id: "e4", name: "Hidden", envType: "standalone" },
];

let client: QueryClient;
let me: ReturnType<typeof makeMe>;
let answer: VulnFindings;
let requests: URL[];
// When set, the findings answer waits for it.
let hold: Promise<void> | undefined;
// Every change the toolbar made, with how it asked for it to be written.
let changes: { patch: FindingsSearchPatch; options: FindingsChangeOptions | undefined }[];

beforeEach(() => {
  me = makeMe({ allEnvironments: "viewer" });
  answer = vulnFindings({ chips: { all: 12, medium: 9, high: 4, critical: 1 } });
  flags.mobile = false;
  requests = [];
  hold = undefined;
  changes = [];
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  setCsrfToken(null);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const url = new URL(req.url);
      if (url.pathname === "/api/me") return Response.json(me);
      if (url.pathname === "/api/environments") return Response.json({ items: ENVIRONMENTS });
      if (url.pathname === "/api/vulns/findings") {
        requests.push(url);
        if (hold) await hold;
        return Response.json(answer);
      }
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  vi.useRealTimers();
  cleanup();
  vi.unstubAllGlobals();
  client.clear();
});

// The page held by state, as the route holds it in the URL: a change is laid over the search and parsed
// again, so the page asks the server for what the URL would say.
function Harness({ initial }: { initial: Record<string, unknown> }) {
  const [search, setSearch] = useState<FindingsSearch>(findingsSearchSchema.parse(initial));
  return (
    <VulnerabilitiesPage
      search={search}
      onChange={(patch, options) => {
        changes.push({ patch, options });
        setSearch((prev) => findingsSearchSchema.parse(applyFindingsPatch(prev, patch)));
      }}
    />
  );
}

function mount(initial: Record<string, unknown> = {}) {
  render(
    <QueryClientProvider client={client}>
      <TestRouter>
        <TooltipProvider>
          <Harness initial={initial} />
        </TooltipProvider>
      </TestRouter>
    </QueryClientProvider>,
  );
}

const last = () => requests[requests.length - 1] as URL;

describe("the severity chips", () => {
  it("read the server's counts, and a zero keeps its word with None found in its name", async () => {
    mount();
    expect(await screen.findByRole("radio", { name: "All 12" })).toBeTruthy();
    expect(screen.getByRole("radio", { name: "Medium and above 9" })).toBeTruthy();
    expect(screen.getByRole("radio", { name: "High and above 4" })).toBeTruthy();
    expect(screen.getByRole("radio", { name: "Critical 1" })).toBeTruthy();
    cleanup();

    answer = vulnFindings({ chips: { all: 12, medium: 9, high: 4, critical: 0 } });
    mount();
    const critical = await screen.findByRole("radio", { name: "Critical None found" });
    // The word is what is drawn; the count is for the accessible name, and is never an empty one.
    expect(critical.textContent).toContain("Critical");
    expect(critical.textContent).toContain("None found");
    expect(critical.textContent?.trim()).not.toBe("");
  });

  it("show their words with no numbers while the first answer is on its way, and the toolbar is usable", async () => {
    let release: () => void = () => {};
    hold = new Promise<void>((resolve) => {
      release = resolve;
    });
    mount();
    expect(await screen.findByRole("radio", { name: "Critical" })).toBeTruthy();
    expect(screen.getByRole("radio", { name: "By CVE" })).toBeTruthy();
    release();
    expect(await screen.findByRole("radio", { name: "Critical 1" })).toBeTruthy();
  });

  it("press High and above into the URL, the next request carries it, and a second press is All", async () => {
    mount();
    await screen.findByRole("radio", { name: "High and above 4" });
    expect(last().searchParams.has("severity")).toBe(false);

    fireEvent.click(screen.getByRole("radio", { name: "High and above 4" }));
    await waitFor(() => expect(last().searchParams.get("severity")).toBe("high"));
    expect(changes[0]?.patch).toEqual({ severity: "high" });
    // A chip pushes a history entry: only typing replaces one.
    expect(changes[0]?.options?.replace).not.toBe(true);
    expect(
      screen.getByRole("radio", { name: "High and above 4" }).getAttribute("aria-checked"),
    ).toBe("true");

    fireEvent.click(screen.getByRole("radio", { name: "High and above 4" }));
    await waitFor(() => expect(last().searchParams.has("severity")).toBe(false));
    expect(screen.getByRole("radio", { name: "All 12" }).getAttribute("aria-checked")).toBe("true");
  });

  it("read severity=low as All", async () => {
    mount({ severity: "low" });
    const all = await screen.findByRole("radio", { name: "All 12" });
    expect(all.getAttribute("aria-checked")).toBe("true");
    expect(last().searchParams.has("severity")).toBe(false);
  });

  it("count nothing in the browser: the numbers are the answer's, whatever the rows hold", async () => {
    answer = vulnFindings({ chips: { all: 99, medium: 50, high: 20, critical: 7 } });
    mount();
    expect(await screen.findByRole("radio", { name: "All 99" })).toBeTruthy();
    expect(screen.getByRole("radio", { name: "Critical 7" })).toBeTruthy();
  });
});

describe("the grouping", () => {
  it("has By image pressed when the URL names none, and By CVE pushes group=cve", async () => {
    mount();
    const image = await screen.findByRole("radio", { name: "By image" });
    expect(image.getAttribute("aria-checked")).toBe("true");

    fireEvent.click(screen.getByRole("radio", { name: "By CVE" }));
    await waitFor(() => expect(last().searchParams.get("group")).toBe("cve"));
    expect(changes[0]?.patch).toEqual({ group: "cve" });
    expect(screen.getByRole("radio", { name: "By CVE" }).getAttribute("aria-checked")).toBe("true");
    expect(screen.getByRole("radio", { name: "By image" }).getAttribute("aria-checked")).toBe(
      "false",
    );
  });

  it("keeps one pressed: pressing the pressed one changes nothing", async () => {
    mount();
    const image = await screen.findByRole("radio", { name: "By image" });
    fireEvent.click(image);
    expect(changes).toEqual([]);
    expect(screen.getByRole("radio", { name: "By image" }).getAttribute("aria-checked")).toBe(
      "true",
    );
  });
});

// The user reads the images of Prod, Staging and Lab, and only the environment of Hidden.
function readsThreeOfFour() {
  me = makeMe({ envs: { e1: "viewer", e2: "viewer", e3: "viewer", e4: "viewer" } });
  me = {
    ...me,
    permissions: {
      ...me.permissions,
      environments: {
        e1: ["images.read", "environments.read"],
        e2: ["images.read", "environments.read"],
        e3: ["images.read", "environments.read"],
        e4: ["environments.read"],
      },
    },
  };
}

async function openEnvironments() {
  const trigger = await screen.findByRole("button", {
    name: /^(Environments|\d+ environments|Prod|Staging|Lab)$/,
  });
  fireEvent.click(trigger);
  return trigger;
}

describe("the search", () => {
  it("writes q after the debounce with replace, and not a key sooner", async () => {
    mount();
    await screen.findByRole("radio", { name: "All 12" });
    const box = screen.getByRole("searchbox", { name: "Search vulnerabilities" });
    expect(box.getAttribute("placeholder")).toBe("Search ID, package or image");

    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    fireEvent.change(box, { target: { value: "openssl" } });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(SEARCH_DEBOUNCE_MS - 1);
    });
    expect(changes).toEqual([]);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1);
    });
    expect(changes).toEqual([{ patch: { q: "openssl" }, options: { replace: true } }]);
  });

  it("takes 200 characters and no more", async () => {
    mount();
    const box = (await screen.findByRole("searchbox", {
      name: "Search vulnerabilities",
    })) as HTMLInputElement;
    expect(box.maxLength).toBe(200);
  });
});

describe("the environments", () => {
  it("lists only the environments with images.read, behind a select-all row", async () => {
    readsThreeOfFour();
    mount();
    const trigger = await openEnvironments();
    expect(trigger.textContent).toBe("Environments");
    expect(await screen.findByRole("checkbox", { name: "All environments" })).toBeTruthy();
    expect(screen.getByRole("checkbox", { name: "Prod" })).toBeTruthy();
    expect(screen.getByRole("checkbox", { name: "Staging" })).toBeTruthy();
    expect(screen.getByRole("checkbox", { name: "Lab" })).toBeTruthy();
    expect(screen.queryByRole("checkbox", { name: "Hidden" })).toBeNull();
    // Nothing is chosen apart from "all": every box is ticked.
    expect(screen.getByRole("checkbox", { name: "Prod" }).getAttribute("aria-checked")).toBe(
      "true",
    );
  });

  it("reads Environments for all, the name for one and a count for a subset, and pushes env", async () => {
    readsThreeOfFour();
    mount();
    await openEnvironments();
    // Unticking one of the three that are all on leaves the other two.
    fireEvent.click(await screen.findByRole("checkbox", { name: "Lab" }));
    await waitFor(() => expect(last().searchParams.get("env")).toBe("e1,e2"));
    expect(changes.at(-1)).toEqual({ patch: { env: "e1,e2" }, options: undefined });
    expect(screen.getByRole("button", { name: "2 environments" })).toBeTruthy();

    fireEvent.click(screen.getByRole("checkbox", { name: "Staging" }));
    await waitFor(() => expect(last().searchParams.get("env")).toBe("e1"));
    expect(screen.getByRole("button", { name: "Prod" })).toBeTruthy();

    // The last one cannot be taken off: the list never shows nothing at all.
    fireEvent.click(screen.getByRole("checkbox", { name: "Prod" }));
    expect(last().searchParams.get("env")).toBe("e1");

    // All environments goes back to every one, which is no env in the URL.
    fireEvent.click(screen.getByRole("checkbox", { name: "All environments" }));
    await waitFor(() => expect(last().searchParams.has("env")).toBe(false));
    expect(screen.getByRole("button", { name: "Environments" })).toBeTruthy();
  });

  it("ticks the environments the address names, and ignores one the user may not read", async () => {
    readsThreeOfFour();
    mount({ env: "e2,e4" });
    const trigger = await openEnvironments();
    await waitFor(() => expect(trigger.textContent).toBe("Staging"));
    expect(screen.getByRole("checkbox", { name: "Staging" }).getAttribute("aria-checked")).toBe(
      "true",
    );
    expect(screen.getByRole("checkbox", { name: "Prod" }).getAttribute("aria-checked")).toBe(
      "false",
    );
  });
});

describe("fix, show ignored and clear", () => {
  it("pushes fixable=nofix from the Fix select", async () => {
    mount();
    const fix = await screen.findByRole("combobox", { name: "Fix" });
    expect(fix.textContent).toContain("Any");
    fireEvent.keyDown(fix, { key: "Enter" });
    fireEvent.keyDown(await screen.findByRole("option", { name: "No fix yet" }), { key: "Enter" });
    await waitFor(() => expect(last().searchParams.get("fixable")).toBe("nofix"));
    expect(changes.at(-1)?.patch).toEqual({ fixable: "nofix" });
    expect(changes.at(-1)?.options?.replace).not.toBe(true);

    fireEvent.keyDown(screen.getByRole("combobox", { name: "Fix" }), { key: "Enter" });
    fireEvent.keyDown(await screen.findByRole("option", { name: "Any" }), { key: "Enter" });
    await waitFor(() => expect(last().searchParams.has("fixable")).toBe(false));
  });

  it("pushes showIgnored=true from the Show ignored switch", async () => {
    mount();
    const toggle = await screen.findByRole("switch", { name: "Show ignored" });
    expect(toggle.getAttribute("aria-checked")).toBe("false");
    fireEvent.click(toggle);
    await waitFor(() => expect(last().searchParams.get("showIgnored")).toBe("true"));
    expect(changes.at(-1)?.patch).toEqual({ showIgnored: true });
    fireEvent.click(screen.getByRole("switch", { name: "Show ignored" }));
    await waitFor(() => expect(last().searchParams.has("showIgnored")).toBe(false));
  });

  it("shows Clear filters only while a filter is on, and clears all but the grouping", async () => {
    mount({ group: "cve" });
    await screen.findByRole("radio", { name: "All 12" });
    expect(screen.queryByRole("button", { name: "Clear filters" })).toBeNull();

    fireEvent.click(screen.getByRole("radio", { name: "High and above 4" }));
    fireEvent.click(screen.getByRole("switch", { name: "Show ignored" }));
    const clear = await screen.findByRole("button", { name: "Clear filters" });
    fireEvent.click(clear);

    await waitFor(() => expect(last().searchParams.has("severity")).toBe(false));
    expect(last().searchParams.has("showIgnored")).toBe(false);
    expect(last().searchParams.get("group")).toBe("cve");
    expect(screen.queryByRole("button", { name: "Clear filters" })).toBeNull();
    expect(screen.getByRole("radio", { name: "By CVE" }).getAttribute("aria-checked")).toBe("true");
    expect(
      within(document.body).getByRole("radio", { name: "All 12" }).getAttribute("aria-checked"),
    ).toBe("true");
  });

  it("counts a search as a filter for Clear filters", async () => {
    mount({ q: "openssl" });
    const clear = await screen.findByRole("button", { name: "Clear filters" });
    fireEvent.click(clear);
    await waitFor(() => expect(last().searchParams.has("q")).toBe(false));
    expect((screen.getByRole("searchbox") as HTMLInputElement).value).toBe("");
  });
});

describe("on a phone", () => {
  beforeEach(() => {
    flags.mobile = true;
  });

  it("draws Group by, the search and a Filters button, and holds the other controls in the sheet", async () => {
    mount();
    expect(await screen.findByRole("radio", { name: "By image" })).toBeTruthy();
    expect(screen.getByRole("searchbox", { name: "Search vulnerabilities" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Filters" })).toBeTruthy();
    // Nothing of the desktop's second row or filters until the sheet is open.
    expect(screen.queryByRole("switch", { name: "Show ignored" })).toBeNull();
    expect(screen.queryByRole("combobox", { name: "Fix" })).toBeNull();
    expect(screen.queryByRole("radio", { name: /^All/ })).toBeNull();
    expect(screen.queryByRole("button", { name: "Clear filters" })).toBeNull();
  });

  it("counts the active filters on the Filters button", async () => {
    mount({ severity: "high", fixable: "fixable" });
    const button = await screen.findByRole("button", { name: "Filters, 2 active" });
    expect(within(button).getByText("2")).toBeTruthy();
  });

  it("does not count the search, which has its own box", async () => {
    mount({ q: "openssl" });
    const button = await screen.findByRole("button", { name: "Filters" });
    expect(within(button).queryByText("1")).toBeNull();
  });

  it("opens a sheet with Environments, Severity, Fix and Show ignored, and applies a change at once", async () => {
    readsThreeOfFour();
    mount();
    fireEvent.click(await screen.findByRole("button", { name: "Filters" }));
    const sheet = await screen.findByRole("dialog", { name: "Filters" });
    expect(within(sheet).getByRole("button", { name: "Environments" })).toBeTruthy();
    expect(within(sheet).getByRole("group", { name: "Severity" })).toBeTruthy();
    expect(within(sheet).getByRole("combobox", { name: "Fix" })).toBeTruthy();
    expect(within(sheet).getByRole("switch", { name: "Show ignored" })).toBeTruthy();

    fireEvent.click(await within(sheet).findByRole("radio", { name: "High and above 4" }));
    await waitFor(() => expect(last().searchParams.get("severity")).toBe("high"));
    fireEvent.click(within(sheet).getByRole("switch", { name: "Show ignored" }));
    await waitFor(() => expect(last().searchParams.get("showIgnored")).toBe("true"));
    // The sheet is still open, and its button and the Filters button count what was set.
    expect(screen.getByRole("dialog", { name: "Filters" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Show results" })).toBeTruthy();
  });

  it("closes on Show results and gives the focus back to the Filters button", async () => {
    mount({ severity: "high" });
    const button = await screen.findByRole("button", { name: "Filters, 1 active" });
    fireEvent.click(button);
    fireEvent.click(await screen.findByRole("button", { name: "Show results" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await waitFor(() => expect(document.activeElement).toBe(button));
    // Show results only closes it: nothing was written.
    expect(changes).toEqual([]);
  });

  it("clears every filter from the sheet's Clear filters", async () => {
    mount({ group: "cve", severity: "high", fixable: "nofix", showIgnored: true });
    fireEvent.click(await screen.findByRole("button", { name: "Filters, 3 active" }));
    const sheet = await screen.findByRole("dialog", { name: "Filters" });
    fireEvent.click(within(sheet).getByRole("button", { name: "Clear filters" }));
    await waitFor(() => expect(last().searchParams.has("severity")).toBe(false));
    expect(last().searchParams.has("fixable")).toBe(false);
    expect(last().searchParams.has("showIgnored")).toBe(false);
    expect(last().searchParams.get("group")).toBe("cve");
    // The sheet is still open, so the button behind it is hidden from the tree: it counts nothing now.
    expect(screen.getByRole("button", { name: "Filters", hidden: true })).toBeTruthy();
    expect(
      within(sheet).getByRole("button", { name: "Clear filters" }).hasAttribute("disabled"),
    ).toBe(true);
  });

  it("scrolls nothing sideways, in the toolbar or in the open sheet", async () => {
    mount();
    expect(await screen.findByRole("radio", { name: "By image" })).toBeTruthy();
    expect(document.querySelector(".overflow-x-auto")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Filters" }));
    await screen.findByRole("dialog", { name: "Filters" });
    expect(document.querySelector(".overflow-x-auto")).toBeNull();
  });
});
