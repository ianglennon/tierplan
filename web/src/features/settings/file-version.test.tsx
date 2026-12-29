// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRouter, RouterProvider } from "@tanstack/react-router";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import { installQuery } from "@/api/selfupdate";
import { TooltipProvider } from "@/components/ui/tooltip";
import { FileVersion } from "@/features/settings/file-version";
import { routeTree } from "@/routeTree.gen";
import "@/i18n";
import { makeMe } from "@/test-me";
import { settled } from "@/test-settle";

// The section of Settings > About about the person's compose or stack file (SELF-07; D-27 to D-32,
// D-54; the UI spec's screen 3). The sentences are the UI spec's, written out in full. The lines and
// commands are made up here: the page shows what the server sends and builds none.

const ADMIN = makeMe({ instanceAdmin: true });

const DIGEST = `sha256:${"0123456789abcdef".repeat(4)}`;
const IMAGE = "ghcr.io/ianglennon/tierplan:0.4";
const COMPOSE_FILE = "/srv/ops/compose.yaml";

const file = (over: object = {}) => ({
  kind: "compose",
  state: "matches",
  reason: "",
  image: IMAGE,
  named: "0.4",
  running: "v0.5.1",
  minor: "0.5",
  proposedLine: "",
  exactLine: "",
  service: "tierplan",
  paths: [] as string[],
  steps: [] as { kind: string; command: string }[],
  withheld: "",
  ...over,
});
const stack = (over: object = {}) => file({ kind: "stack", ...over });

const corrected = {
  proposedLine: "image: ghcr.io/ianglennon/tierplan:0.5",
  exactLine: `image: ghcr.io/ianglennon/tierplan:0.5.1@${DIGEST}`,
};
const older = (over: object = {}) =>
  file({ state: "older", paths: [COMPOSE_FILE], ...corrected, ...over });

const install = (fileImage: object | null) => ({
  shape: "compose",
  reason: "",
  socketPath: "/var/run/docker.sock",
  stack: "",
  project: "ops",
  service: "tierplan",
  container: "ops-tierplan-1",
  node: null,
  projectDir: "/srv/ops",
  image: "ghcr.io/ianglennon/tierplan:0.5.1",
  capability: { verdict: "yes", reasons: [], partial: false },
  noCommand: "up_to_date",
  manual: null,
  fileImage,
});

let me: typeof ADMIN;
let calls: string[];
let installAnswer: () => Response | Promise<Response>;

const answers = (fileImage: object | null) => () => Response.json(install(fileImage));
const failing = () => Response.json({}, { status: 500 });

// An answer that a test gives when it chooses.
function later() {
  let give: (response: Response) => void = () => {};
  const promise = new Promise<Response>((resolve) => {
    give = resolve;
  });
  return { answer: () => promise, give: (response: Response) => act(async () => give(response)) };
}

async function serve(input: Request | string): Promise<Response> {
  const url = new URL(typeof input === "string" ? input : input.url, window.location.origin);
  const path = url.pathname;
  calls.push(`${typeof input === "string" ? "GET" : input.method} ${path}`);
  if (path === "/api/me") return Response.json(me);
  if (path === "/api/settings/install") return installAnswer();
  if (path === "/api/version") {
    return Response.json({
      version: "v0.5.1",
      display: "v0.5.1 (bbbbbbb)",
      commit: "bbbbbbb",
      sourceUrl: "https://example.test",
      sourceTreeUrl: "https://example.test/tree",
    });
  }
  if (path === "/api/instance") {
    return Response.json({ instanceName: "Lab", needsSetup: false, rememberDays: 30 });
  }
  if (path === "/api/environments") return Response.json({ items: [] });
  if (path === "/api/warnings") return Response.json({ items: [] });
  if (path === "/third-party-notices.json") return Response.json([]);
  return Response.json({}, { status: 404 });
}

beforeEach(() => {
  me = ADMIN;
  calls = [];
  installAnswer = answers(file());
  setCsrfToken("csrf");
  queryClient.setDefaultOptions({ queries: { retry: false, refetchOnWindowFocus: false } });
  vi.stubGlobal("fetch", vi.fn(serve));
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  queryClient.clear();
  setCsrfToken(null);
  window.localStorage.clear();
  document.title = "";
});

function renderSection() {
  return render(
    <QueryClientProvider client={queryClient}>
      <TooltipProvider>
        <FileVersion />
      </TooltipProvider>
    </QueryClientProvider>,
  );
}

const section = () => document.getElementById("file-version") as HTMLElement;
const within_ = () => within(section());
const heading = (name = "Your compose file") => screen.getByRole("heading", { level: 2, name });
// The paragraphs and lists of facts under the heading, in the order they are read. The steps have
// tests of their own.
const blocks = () =>
  Array.from(section().querySelectorAll("p, dl"))
    .filter((el) => el.closest('[data-slot="file-steps"]') === null)
    .map((el) => (el.tagName === "DL" ? "facts" : el.textContent))
    .slice(1);
const facts = () =>
  Array.from(section().querySelectorAll("dt"), (dt) => [
    dt.textContent,
    ...Array.from(dt.parentElement?.querySelectorAll("dd") ?? [])
      .filter((dd) => {
        let el = dd.previousElementSibling;
        while (el && el.tagName !== "DT") el = el.previousElementSibling;
        return el === dt;
      })
      .map((dd) => dd.textContent),
  ]);
const reread = async () => {
  await act(() => queryClient.refetchQueries({ queryKey: installQuery.queryKey }));
  await act(() => settled(queryClient));
};

async function shows(fileImage: object | null) {
  installAnswer = answers(fileImage);
  renderSection();
  await waitFor(() => expect(calls).toContain("GET /api/settings/install"));
  await act(() => settled(queryClient));
}

const DESCRIPTION = "What it named when it was last applied. TierPlan never opens the file.";
const named = (noun: string) => `When it was last applied, your ${noun} named ${IMAGE}.`;
const MATCHES = "That matches the TierPlan that's running.";
const newer = (noun: string) =>
  `When it was last applied, your ${noun} named ${IMAGE}, which is newer than the TierPlan that's running.`;
const CANNOT = "TierPlan can't tell how that compares with the version that's running.";
const noImage = (noun: string) => `TierPlan can't tell which version your ${noun} named.`;
const notRead = (noun: string) =>
  `TierPlan couldn't read which image your ${noun} last named. Choose Check again under Update readiness.`;
const WORKER =
  "TierPlan runs on a swarm worker, so it can't read which image your stack file last named. Check its image line before your next deploy.";
const NEWER_DATABASE = "An older TierPlan won't start on a database that a newer one has changed.";
const IF_OLDER =
  "If it's an older TierPlan, it won't start on a database that a newer one has changed.";
const NO_PATH = "TierPlan can't name the file this was started from.";

describe("the file section: each state has its row of the states table", () => {
  it.each([
    ["compose matches", file(), `${named("compose file")} ${MATCHES}`, true],
    ["stack matches", stack(), `${named("stack file")} ${MATCHES}`, true],
    ["compose newer", file({ state: "newer" }), newer("compose file"), true],
    ["stack newer", stack({ state: "newer" }), newer("stack file"), true],
    ["compose unknown", file({ state: "unknown" }), `${named("compose file")} ${CANNOT}`, true],
    ["stack unknown", stack({ state: "unknown" }), `${named("stack file")} ${CANNOT}`, true],
    [
      "compose unknown, no image",
      file({ state: "unknown", image: "" }),
      noImage("compose file"),
      true,
    ],
    [
      "stack unknown, no image",
      stack({ state: "unknown", image: "" }),
      noImage("stack file"),
      true,
    ],
    [
      "stack on a worker",
      stack({ state: "unreadable", reason: "worker", image: "" }),
      WORKER,
      false,
    ],
    [
      "stack not read",
      stack({ state: "unreadable", reason: "not_read", image: "" }),
      notRead("stack file"),
      false,
    ],
    [
      "compose not read",
      file({ state: "unreadable", reason: "not_read", image: "" }),
      notRead("compose file"),
      false,
    ],
    [
      "a reason the page does not know",
      stack({ state: "unreadable", reason: "later_word", image: "" }),
      notRead("stack file"),
      false,
    ],
    [
      "a state the page does not know",
      file({ state: "later_word" }),
      `${named("compose file")} ${CANNOT}`,
      true,
    ],
  ])("%s", async (_name, body, sentence, muted) => {
    await shows(body);
    const stackFile = body.kind === "stack";
    expect(heading(stackFile ? "Your stack file" : "Your compose file").tabIndex).toBe(-1);
    expect(within_().getByText(DESCRIPTION)).toBeTruthy();
    expect(blocks()).toEqual([sentence]);
    const said = section().querySelectorAll("p")[1];
    expect(said?.classList.contains("text-muted-foreground")).toBe(muted);
    expect(section().querySelector("svg, h3, ol, dl, a, button")).toBeNull();
    expect(section().textContent).not.toContain("later_word");
  });

  it("draws the image reference whole, in mono, breaking anywhere", async () => {
    const image = `registry.example.test:5000/${"a".repeat(220)}:0.4`;
    await shows(file({ image }));
    const code = within_().getByText(image);
    expect(code.tagName).toBe("CODE");
    expect(code.className).toContain("font-mono");
    expect(code.className).toContain("break-all");
    expect(section().querySelector("[title], .truncate")).toBeNull();
  });

  it("has the id and the classes of a section of About", async () => {
    await shows(file());
    const region = screen.getByRole("region", { name: "Your compose file" });
    expect(region.id).toBe("file-version");
    for (const name of ["min-w-0", "scroll-mt-4", "text-sm"]) {
      expect(region.classList.contains(name)).toBe(true);
    }
  });
});

describe("the file section: older and another image", () => {
  it.each([
    [
      "compose older",
      older(),
      [
        "When it was last applied, your compose file named TierPlan v0.4. TierPlan now runs v0.5.1.",
        `Compose can start v0.4 again, for example after any change to the service. ${NEWER_DATABASE}`,
        "facts",
      ],
    ],
    [
      "stack older",
      stack({ state: "older", ...corrected }),
      [
        "When it was last applied, your stack file named TierPlan v0.4. TierPlan now runs v0.5.1.",
        `The next docker stack deploy of that file can start v0.4 again. ${NEWER_DATABASE}`,
        "facts",
      ],
    ],
    [
      "compose another image",
      older({ state: "other_image", named: "" }),
      [
        "When it was last applied, your compose file named another image than the one TierPlan runs.",
        `Compose can start that image again. ${IF_OLDER}`,
        "facts",
      ],
    ],
    [
      "stack another image",
      stack({ state: "other_image", named: "", ...corrected }),
      [
        "When it was last applied, your stack file named another image than the one TierPlan runs.",
        `The next docker stack deploy of that file can start that image again. ${IF_OLDER}`,
        "facts",
      ],
    ],
  ])("%s has the warning box and the facts", async (_name, body, expected) => {
    await shows(body);
    expect(blocks()).toEqual(expected);
    const icon = section().querySelector("svg.lucide-triangle-alert");
    expect(icon?.getAttribute("aria-hidden")).toBe("true");
    expect(within_().queryByRole("alert")).toBeNull();
    const box = icon?.parentElement as HTMLElement;
    expect(box.querySelectorAll("p")).toHaveLength(2);
    expect(box.querySelector("p")?.parentElement?.className).toContain("wrap-anywhere");
  });

  it("has the box, the facts and then the steps", async () => {
    await shows(older({ paths: [] }));
    const order = Array.from(
      section().querySelectorAll("h2, svg.lucide-triangle-alert, dl, h3, ol, a"),
      (el) => el.tagName.toLowerCase(),
    );
    expect(order).toEqual(["h2", "svg", "dl", "h3", "ol", "a"]);
  });

  it("names the image, the version and each file it was started from", async () => {
    const other = "/srv/ops/compose.override.yaml";
    await shows(older({ paths: [COMPOSE_FILE, other] }));
    expect(facts()).toEqual([
      ["Image applied", IMAGE],
      ["Running now", "v0.5.1"],
      ["Started from", COMPOSE_FILE, other],
    ]);
    expect(within_().queryByText(NO_PATH)).toBeNull();
    for (const value of [IMAGE, COMPOSE_FILE, other]) {
      const el = within(section().querySelector("dl") as HTMLElement).getByText(value);
      expect(el.className).toContain("font-mono");
      expect(el.className).toContain("break-all");
    }
  });

  it("says after the facts that no file can be named", async () => {
    await shows(older({ paths: [] }));
    expect(facts()).toEqual([
      ["Image applied", IMAGE],
      ["Running now", "v0.5.1"],
    ]);
    expect(blocks().slice(2)).toEqual(["facts", NO_PATH]);
  });

  it("has no path and no line about one for a stack", async () => {
    await shows(stack({ state: "older", ...corrected, paths: [COMPOSE_FILE] }));
    expect(facts()).toEqual([
      ["Image applied", IMAGE],
      ["Running now", "v0.5.1"],
    ]);
    expect(section().textContent).not.toContain(NO_PATH);
    expect(section().textContent).not.toContain(COMPOSE_FILE);
  });
});

describe("the file section is not drawn", () => {
  it.each([
    ["an install without a file", null],
    ["a kind of file the page does not know", file({ kind: "later_word" })],
  ])("for %s", async (_name, body) => {
    await shows(body);
    expect(section()).toBeNull();
  });

  it("while the install is read", async () => {
    const held = later();
    installAnswer = held.answer;
    renderSection();
    await waitFor(() => expect(calls).toContain("GET /api/settings/install"));
    expect(document.body.textContent).toBe("");
    await held.give(Response.json(install(file())));
    expect(await screen.findByRole("heading", { name: "Your compose file" })).toBeTruthy();
  });

  it("after a failed read, also with an earlier answer", async () => {
    installAnswer = failing;
    renderSection();
    await waitFor(() => expect(calls).toContain("GET /api/settings/install"));
    await act(() => settled(queryClient));
    expect(section()).toBeNull();
    installAnswer = answers(older());
    await reread();
    expect(section()).not.toBeNull();
    installAnswer = failing;
    await reread();
    expect(section()).toBeNull();
  });
});

describe("the file section on Settings > About", () => {
  async function open(path: string) {
    const router = createRouter({
      routeTree,
      context: { queryClient },
      history: createMemoryHistory({ initialEntries: [path] }),
    });
    render(
      <QueryClientProvider client={queryClient}>
        <RouterProvider router={router} />
      </QueryClientProvider>,
    );
    return router;
  }
  const watchScroll = () => vi.spyOn(Element.prototype, "scrollIntoView");
  const arrived = async (scrolled: ReturnType<typeof watchScroll>) => {
    await waitFor(() => expect(document.activeElement).toBe(heading()));
    expect(scrolled.mock.contexts).toContain(section());
    expect(scrolled.mock.calls).toContainEqual([{ block: "start" }]);
  };
  const reads = () => calls.filter((c) => c === "GET /api/settings/install").length;
  const installHeading = () => screen.getByRole("heading", { name: "How TierPlan was installed" });

  it("stands directly under Last update", async () => {
    await open("/settings/about");
    await screen.findByRole("heading", { name: "Your compose file" });
    const headings = screen.getAllByRole("heading", { level: 2 }).map((h) => h.textContent);
    expect(headings.indexOf("Your compose file")).toBe(headings.indexOf("Last update") + 1);
    expect(headings.indexOf("How TierPlan was installed")).toBe(
      headings.indexOf("Your compose file") + 1,
    );
  });

  it("is not there for somebody without settings.read", async () => {
    me = makeMe({ instanceAdmin: false, permissions: { global: [], environments: {} } });
    await open("/settings/about");
    await waitFor(() => expect(calls).toContain("GET /api/me"));
    await act(() => settled(queryClient));
    expect(screen.queryByRole("heading", { name: "Your compose file" })).toBeNull();
    expect(reads()).toBe(0);
  });

  it("takes the focus when an address that names it is opened, once it is there", async () => {
    const scrolled = watchScroll();
    const held = later();
    installAnswer = held.answer;
    await open("/settings/about#file-version");
    await screen.findByRole("heading", { name: "Last update" });
    expect(section()).toBeNull();
    await held.give(Response.json(install(older())));
    await screen.findByRole("heading", { name: "Your compose file" });
    await arrived(scrolled);
    await act(() => settled(queryClient));
    expect(reads()).toBe(1);
  });

  it("takes the focus when the router brings a person to it, and when About is open", async () => {
    const scrolled = watchScroll();
    const router = await open("/settings/about");
    await screen.findByRole("heading", { name: "Your compose file" });
    await act(() => settled(queryClient));
    expect(document.activeElement).not.toBe(heading());
    expect(reads()).toBe(1);
    await act(() => router.navigate({ to: "/settings/about", hash: "file-version" }));
    await arrived(scrolled);
    await act(() => settled(queryClient));
    expect(reads()).toBe(2);
    await act(() => router.navigate({ to: "/settings/general" }));
    await waitFor(() => expect(section()).toBeNull());
    await act(() => router.navigate({ to: "/settings/about", hash: "file-version" }));
    await screen.findByRole("heading", { name: "Your compose file" });
    await arrived(scrolled);
  });

  it("takes no focus when it appears at another address", async () => {
    const scrolled = watchScroll();
    await open("/settings/about");
    await screen.findByRole("heading", { name: "Your compose file" });
    await act(() => settled(queryClient));
    expect(document.activeElement).toBe(document.body);
    expect(scrolled.mock.contexts).not.toContain(section());
  });

  it.each([
    ["there is no file any more", answers(null)],
    ["the read fails", failing],
  ])("hands the focus to the install section when %s", async (_name, next) => {
    await open("/settings/about#file-version");
    await waitFor(() => expect(document.activeElement).toBe(heading()));
    await act(() => settled(queryClient));
    installAnswer = next;
    await reread();
    expect(section()).toBeNull();
    expect(document.activeElement).toBe(installHeading());
  });

  it("leaves the focus where the person put it when it goes", async () => {
    await open("/settings/about#file-version");
    await waitFor(() => expect(document.activeElement).toBe(heading()));
    await act(() => settled(queryClient));
    const elsewhere = screen.getByRole("heading", { name: "Last update" });
    elsewhere.focus();
    installAnswer = answers(null);
    await reread();
    expect(section()).toBeNull();
    expect(document.activeElement).toBe(elsewhere);
  });

  it("keeps the focus on a copy button through a read, and on the heading when it goes", async () => {
    const steps = [{ kind: "compose_pull", command: "docker compose pull tierplan" }];
    installAnswer = answers(older({ steps }));
    await open("/settings/about");
    const name = "Copy the pull command for the corrected file";
    const button = await screen.findByRole("button", { name });
    await act(() => settled(queryClient));
    button.focus();
    installAnswer = answers(
      older({ steps: [{ kind: "compose_pull", command: "docker compose -p ops pull tierplan" }] }),
    );
    await reread();
    expect(document.activeElement).toBe(button);
    installAnswer = answers(file());
    await reread();
    expect(screen.queryByRole("button", { name })).toBeNull();
    expect(document.activeElement).toBe(heading());
  });

  it("reads the warnings again when what it says of the file changes", async () => {
    const warnings = () => calls.filter((c) => c === "GET /api/warnings").length;
    await open("/settings/about");
    await screen.findByRole("heading", { name: "Your compose file" });
    await act(() => settled(queryClient));
    const before = warnings();
    expect(before).toBeGreaterThan(0);
    installAnswer = answers(older());
    await reread();
    expect(warnings()).toBe(before + 1);
  });
});
