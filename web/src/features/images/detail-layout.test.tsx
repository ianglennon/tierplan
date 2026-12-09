// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRouter, RouterProvider } from "@tanstack/react-router";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { toast } from "sonner";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { detailRetry } from "@/api/container-detail";
import type { ImageDetail } from "@/api/images";
import { queryClient } from "@/api/query-client";
import { FakeEventSource } from "@/features/dashboard/fake-event-source";
import { routeTree } from "@/routeTree.gen";
import "@/i18n";
import { makeMe } from "@/test-me";
import { vulnImage, vulnSummary, vulnVerdict } from "@/test-vulns";

// The image page: header, Dangling and node-count badges, Pull… and More, the Overview
// tab and the states of loading, failing and being gone (plan 05-14, RES-09, D-18).

const ENV = "e1";
const ID = `sha256:${"a".repeat(64)}`;
const PAGE = `/env/${ENV}/images/${ID}`;

function detail(extra: Partial<ImageDetail> = {}): ImageDetail {
  return {
    id: ID,
    shortId: "a".repeat(12),
    names: [
      { name: "nginx:1.27", kind: "tag" },
      { name: "nginx:latest", kind: "tag" },
      { name: `nginx@sha256:${"c".repeat(64)}`, kind: "digest" },
    ],
    dangling: false,
    size: 4096,
    created: "2026-10-01T10:00:00Z",
    os: "linux",
    architecture: "arm64",
    variant: "v8",
    labels: { maintainer: "ops" },
    nodes: [{ nodeId: "n1", name: "node-1", present: true, names: ["nginx:1.27"] }],
    notReporting: [],
    ...extra,
  };
}

interface Sent {
  method: string;
  path: string;
  search: string;
}

let sent: Sent[];
let me: ReturnType<typeof makeMe>;
let answer: () => Response | Promise<Response>;
let inspectAnswer: () => Response | Promise<Response>;
let historyAnswer: () => Response | Promise<Response>;
let usedByAnswer: () => Response | Promise<Response>;
let envType: "standalone" | "swarm";
// What the vulnerability reads answer, the scan starts the page sent and the job a running scan reads.
let vulnImagesAnswer: () => Response | Promise<Response>;
let summaryAnswer: () => Response | Promise<Response>;
let scanPosts: unknown[];
const defaults = queryClient.getDefaultOptions();

beforeEach(() => {
  sent = [];
  scanPosts = [];
  vulnImagesAnswer = () =>
    Response.json({
      images: [vulnImage({ imageIds: [ID], repositories: ["docker.io/library/nginx"] })],
    });
  summaryAnswer = () => Response.json(vulnSummary());
  envType = "standalone";
  me = makeMe({ envs: { [ENV]: "admin" } });
  answer = () => Response.json(detail());
  inspectAnswer = () =>
    Response.json({
      masked: true,
      inspect: { Id: ID, Config: { Env: ["API_KEY=<hidden>"] } },
    });
  usedByAnswer = () =>
    Response.json({
      items: [],
      usedByContainers: 0,
      usedByServices: 0,
      notReporting: [],
    });
  historyAnswer = () =>
    Response.json({
      layers: [
        {
          id: `sha256:${"b".repeat(64)}`,
          createdBy: "RUN build",
          size: 1024,
          created: "2026-10-01T10:00:00Z",
          comment: "",
        },
      ],
    });
  queryClient.setDefaultOptions({ queries: { retry: false, refetchOnWindowFocus: false } });
  detailRetry.attempts = 0;
  setCsrfToken(null);
  FakeEventSource.reset();
  vi.stubGlobal("EventSource", FakeEventSource);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const url = new URL(req.url);
      // The client writes the colon of an image ID as %3A.
      const path = decodeURIComponent(url.pathname);
      sent.push({ method: req.method, path, search: url.search });
      switch (path) {
        case "/api/instance":
          return Response.json({ instanceName: "Lab", needsSetup: false, rememberDays: 30 });
        case "/api/me":
          return Response.json(me);
        case "/api/version":
          return Response.json({
            commit: "",
            display: "v0.1.0",
            sourceTreeUrl: "https://example.test/tree",
            sourceUrl: "https://example.test",
            version: "v0.1.0",
          });
        case "/api/environments":
          return Response.json({
            items: [
              {
                id: ENV,
                name: "Lab host",
                kind: "local",
                type: envType,
                envType,
                enabled: true,
                isSelfHost: true,
                createdAt: "2026-10-01T10:00:00Z",
                status: { state: "online" },
              },
            ],
            total: 1,
          });
        case `/api/env/${ENV}/summary`:
          return Response.json({
            environment: { id: ENV, name: "Lab host", type: envType, status: { state: "online" } },
            engine: { name: "Docker Engine", version: "29.1.0", apiVersion: "1.52" },
            counts: {
              containers: 0,
              containersRunning: 0,
              containersStopped: 0,
              images: 1,
              volumes: 0,
              networks: 0,
            },
            isWorker: false,
            fetchedAt: "2026-10-01T10:00:00Z",
          });
        case `/api/env/${ENV}/images/${ID}`:
          return answer();
        case `/api/env/${ENV}/images/${ID}/inspect`:
          return inspectAnswer();
        case `/api/env/${ENV}/images/${ID}/history`:
          return historyAnswer();
        case `/api/env/${ENV}/images/tags`:
          return Response.json({
            repo: "library/nginx",
            host: "docker.io",
            credential: null,
            tags: [{ name: "1.27" }],
            hidden: 0,
            total: 1,
            more: false,
            page: 0,
            capped: false,
            limit: 10000,
          });
        case `/api/env/${ENV}/images/${ID}/used-by`:
          return usedByAnswer();
        case `/api/env/${ENV}/vulns/images`:
          return vulnImagesAnswer();
        case `/api/env/${ENV}/vulns/summary`:
          return summaryAnswer();
        case `/api/env/${ENV}/vulns/scan`:
          scanPosts.push(await req.json());
          return Response.json({ jobId: "j1", items: 1 }, { status: 202 });
        case `/api/env/${ENV}/vulns/scan/jobs/j1`:
          return Response.json({
            id: "j1",
            createdAt: "2026-12-09T10:00:00Z",
            finishedAt: "",
            force: false,
            image: ID,
            platform: "linux/amd64",
            scope: "image",
            stack: "",
            state: "running",
            done: 0,
            total: 1,
            items: [],
          });
        case `/api/env/${ENV}/images/pull-targets`:
          return Response.json({ nodes: [] });
        case `/api/env/${ENV}/images`:
          return Response.json({
            items: [],
            total: 0,
            truncated: false,
            nodes: [],
            notReporting: [],
          });
      }
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  toast.dismiss();
  cleanup();
  vi.unstubAllGlobals();
  queryClient.clear();
  queryClient.setDefaultOptions(defaults);
  detailRetry.attempts = 1;
  document.title = "";
});

function renderAt(path = PAGE) {
  const router = createRouter({
    routeTree,
    history: createMemoryHistory({ initialEntries: [path] }),
  });
  render(
    <QueryClientProvider client={queryClient}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
  return router;
}

describe("image page header", () => {
  it("shows the breadcrumb and the first tag as the title in mono, and sets the document title", async () => {
    renderAt();
    const heading = await screen.findByRole("heading", { level: 2, name: "nginx:1.27" });
    expect(heading.className).toContain("font-mono");
    expect(heading.className).toContain("line-clamp-2");
    const crumb = screen.getByRole("navigation", { name: "Breadcrumb" });
    expect(within(crumb).getByRole("link", { name: "Images" }).getAttribute("href")).toBe(
      `/env/${ENV}/images`,
    );
    expect(within(crumb).getByText("nginx:1.27")).toBeTruthy();
    expect(screen.queryByText("Dangling")).toBeNull();
    await waitFor(() => expect(document.title).toContain("nginx:1.27"));
    expect(sent.some((s) => s.path === `/api/env/${ENV}/images/${ID}`)).toBe(true);
  });

  it("shows the tabs and a skeleton before the image has loaded, then the Overview with its cards", async () => {
    let release: (r: Response) => void = () => undefined;
    answer = () => new Promise<Response>((resolve) => (release = resolve));
    renderAt();
    expect(await screen.findByRole("tab", { name: "Overview" })).toBeTruthy();
    expect(screen.queryByRole("heading", { level: 2 })).toBeNull();
    release(Response.json(detail()));
    expect(await screen.findByRole("region", { name: "Names" })).toBeTruthy();
    expect(screen.getByRole("region", { name: "Details" })).toBeTruthy();
    expect(screen.getByRole("region", { name: "Labels" })).toBeTruthy();
  });

  it("calls an untagged image by its short ID and badges it Dangling", async () => {
    answer = () => Response.json(detail({ names: [], dangling: true }));
    renderAt();
    expect(await screen.findByRole("heading", { level: 2, name: "a".repeat(12) })).toBeTruthy();
    expect(screen.getByText("Dangling")).toBeTruthy();
    expect(await screen.findByText("No names. This image is dangling.")).toBeTruthy();
  });

  it("badges a swarm image with the nodes that have it and shows the On nodes card", async () => {
    envType = "swarm";
    answer = () =>
      Response.json(
        detail({
          nodes: [
            { nodeId: "n1", name: "mgr-1", present: true, names: ["nginx:1.27"] },
            { nodeId: "n2", name: "mgr-2", present: true, names: ["nginx:1.27", "nginx:latest"] },
            { nodeId: "n3", name: "wrk-1", present: false, names: [] },
          ],
        }),
      );
    renderAt();
    expect(await screen.findByText("on 2/3 nodes")).toBeTruthy();
    const card = await screen.findByRole("region", { name: "On nodes" });
    expect(within(card).getByText("mgr-2")).toBeTruthy();
    expect(within(card).getByText("Not on this node")).toBeTruthy();
  });

  it("has no On nodes card on a standalone host", async () => {
    renderAt();
    await screen.findByRole("region", { name: "Names" });
    expect(screen.queryByRole("region", { name: "On nodes" })).toBeNull();
  });

  it("passes the node of the address on to the read", async () => {
    renderAt(`${PAGE}?node=n1`);
    await screen.findByRole("heading", { level: 2, name: "nginx:1.27" });
    expect(
      sent.some((s) => s.path === `/api/env/${ENV}/images/${ID}` && s.search === "?node=n1"),
    ).toBe(true);
  });
});

describe("image page actions", () => {
  it("opens the pull form with the first tag from Pull…", async () => {
    renderAt();
    fireEvent.click(await screen.findByRole("button", { name: "Pull nginx:1.27 again" }));
    const dialog = await screen.findByRole("dialog");
    expect((within(dialog).getByLabelText("Image") as HTMLInputElement).value).toBe("nginx:1.27");
  });

  it("makes Pull… unavailable, with the reason, for a viewer", async () => {
    me = makeMe({ envs: { [ENV]: "viewer" } });
    renderAt();
    const button = await screen.findByRole("button", { name: "Pull nginx:1.27 again" });
    expect(button.getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(button);
    expect((await screen.findAllByText("Needs Operator")).length).toBeGreaterThan(0);
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("makes Remove… unavailable, with the reason, for a viewer", async () => {
    me = makeMe({ envs: { [ENV]: "viewer" } });
    renderAt();
    const button = await screen.findByRole("button", { name: "Remove nginx:1.27" });
    expect(button.getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(button);
    expect((await screen.findAllByText("Needs Operator")).length).toBeGreaterThan(0);
    expect(screen.queryByRole("alertdialog")).toBeNull();
  });

  it("removes the image from Remove…, and the page turns to the gone state", async () => {
    let removed = false;
    const inner = answer;
    answer = () =>
      removed
        ? Response.json(
            { title: "gone", status: 404, type: "image_not_found" },
            { status: 404, headers: { "Content-Type": "application/problem+json" } },
          )
        : inner();
    const fetchStub = globalThis.fetch;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (req: Request) => {
        if (new URL(req.url).pathname === `/api/env/${ENV}/images/remove`) {
          sent.push({ method: req.method, path: new URL(req.url).pathname, search: "" });
          removed = true;
          return Response.json({ results: [{ nodeId: "n1", imageId: ID, result: "done" }] });
        }
        return fetchStub(req);
      }),
    );
    renderAt();
    fireEvent.click(await screen.findByRole("button", { name: "Remove nginx:1.27" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(within(dialog).getByText("Remove nginx:1.27?")).toBeTruthy();
    fireEvent.click(within(dialog).getByRole("button", { name: "Remove image" }));
    expect(await screen.findByText("This image is gone")).toBeTruthy();
    expect(sent.filter((s) => s.path.endsWith("/images/remove"))).toHaveLength(1);
  });

  it("shows the in-use callout with what uses the image and makes Remove… unavailable while every node's copy is used", async () => {
    usedByAnswer = () =>
      Response.json({
        items: [
          {
            kind: "container",
            id: "c1",
            name: "old-cache",
            nodeId: "n1",
            node: "node-1",
            state: "exited",
            matchedBy: "image_id",
          },
          {
            kind: "service",
            id: "s1",
            name: "proxy",
            nodeId: "",
            node: "",
            state: "no_tasks",
            matchedBy: "tag",
          },
        ],
        usedByContainers: 1,
        usedByServices: 1,
        notReporting: [],
      });
    renderAt();
    const alert = await screen.findByText("nginx:1.27 is in use");
    const callout = alert.closest("[role=alert]") as HTMLElement;
    expect(callout.textContent).toContain(
      "Stopped containers and swarm services that mention it count, even with no running tasks. Remove them first.",
    );
    expect(within(callout).getByText("old-cache on node-1")).toBeTruthy();
    expect(within(callout).getByText("Service proxy")).toBeTruthy();
    const remove = screen.getByRole("button", { name: "Remove nginx:1.27" });
    expect(remove.getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(remove);
    expect(
      (await screen.findAllByText("In use by 1 container, 1 service. Open it to see what uses it."))
        .length,
    ).toBeGreaterThan(0);
    expect(screen.queryByRole("alertdialog")).toBeNull();
  });

  it("shows no in-use callout and an available Remove… when nothing uses the image", async () => {
    renderAt();
    const remove = await screen.findByRole("button", { name: "Remove nginx:1.27" });
    expect(screen.queryByText("nginx:1.27 is in use")).toBeNull();
    expect(remove.getAttribute("aria-disabled")).not.toBe("true");
  });

  it("has Copy image ID under More", async () => {
    const write = vi.fn(async () => undefined);
    vi.stubGlobal("navigator", { ...navigator, clipboard: { writeText: write } });
    renderAt();
    const more = await screen.findByRole("button", { name: "More actions" });
    fireEvent.pointerDown(more, { button: 0, ctrlKey: false });
    fireEvent.click(more);
    fireEvent.click(await screen.findByRole("menuitem", { name: "Copy image ID" }));
    await waitFor(() => expect(write).toHaveBeenCalledWith(ID));
  });
});

async function openMore() {
  const more = await screen.findByRole("button", { name: "More actions" });
  fireEvent.pointerDown(more, { button: 0, ctrlKey: false });
  fireEvent.click(more);
}

describe("image page vulnerabilities", () => {
  it("shows the long badge in the header, linking a vulnerable image to its repository's findings", async () => {
    vulnImagesAnswer = () =>
      Response.json({
        images: [
          vulnImage({
            imageIds: [ID],
            repositories: ["docker.io/library/nginx"],
            badge: { dbAgeDays: 0, dbLevel: "current", reason: "", state: "vulnerable" },
            verdict: vulnVerdict({ notifyHigh: 3, notifyMedium: 4 }),
          }),
        ],
      });
    renderAt();
    const badge = await screen.findByTestId("vuln-badge");
    expect(badge.textContent).toContain("3 High · 4 Medium");
    expect(decodeURIComponent(badge.getAttribute("href") ?? "")).toBe(
      "/vulnerabilities?env=e1&q=docker.io/library/nginx",
    );
  });

  it("links a clean image too, and reads Not scanned for an image the list does not hold", async () => {
    renderAt();
    const clean = await screen.findByTestId("vuln-badge");
    expect(clean.textContent).toContain("None found");
    expect(decodeURIComponent(clean.getAttribute("href") ?? "")).toBe(
      "/vulnerabilities?env=e1&q=docker.io/library/nginx",
    );
    cleanup();
    queryClient.clear();
    vulnImagesAnswer = () => Response.json({ images: [] });
    renderAt();
    expect((await screen.findByTestId("vuln-badge")).textContent).toContain("Not scanned");
  });

  it("reads Unavailable, never None found, when the images read fails", async () => {
    vulnImagesAnswer = () => Response.json({}, { status: 500 });
    renderAt();
    await waitFor(() =>
      expect(screen.getByTestId("vuln-badge").textContent).toContain("Unavailable"),
    );
    expect(screen.queryByText("None found")).toBeNull();
  });

  it("starts a scan of this image on its platform from Scan now under More", async () => {
    renderAt();
    await openMore();
    fireEvent.click(await screen.findByRole("menuitem", { name: "Scan now" }));
    await waitFor(() => expect(scanPosts).toEqual([{ image: ID, platform: "linux/amd64" }]));
  });

  it.each([
    ["a local environment", { local: true }],
    ["an environment with scanning off", { scanOn: false }],
  ])("offers no Scan now on %s", async (_name, over) => {
    summaryAnswer = () => Response.json(vulnSummary(over));
    renderAt();
    await screen.findByTestId("vuln-badge");
    await openMore();
    await screen.findByRole("menuitem", { name: "Copy image ID" });
    await waitFor(() => expect(screen.queryByRole("menuitem", { name: "Scan now" })).toBeNull());
  });

  it("makes Scan now unavailable for a viewer and sends nothing", async () => {
    me = makeMe({ envs: { [ENV]: "viewer" } });
    renderAt();
    await openMore();
    const item = await screen.findByRole("menuitem", { name: "Scan now" });
    await waitFor(() => expect(item.getAttribute("aria-disabled")).toBe("true"));
    fireEvent.click(item);
    expect(scanPosts).toEqual([]);
  });

  it("reads Scanning… when the summary lists a running scan of this image", async () => {
    summaryAnswer = () =>
      Response.json(
        vulnSummary({
          scans: [
            {
              done: 0,
              image: ID,
              jobId: "j1",
              platform: "linux/amd64",
              scope: "image",
              stack: "",
              state: "running",
              total: 1,
            },
          ],
        }),
      );
    renderAt();
    await openMore();
    expect(await screen.findByRole("menuitem", { name: "Scanning…" })).toBeTruthy();
    expect(scanPosts).toEqual([]);
  });

  it("does not read Scanning… for a running scan of another image", async () => {
    summaryAnswer = () =>
      Response.json(
        vulnSummary({
          scans: [
            {
              done: 0,
              image: "redis:8",
              jobId: "j1",
              platform: "",
              scope: "image",
              stack: "",
              state: "running",
              total: 1,
            },
          ],
        }),
      );
    renderAt();
    await screen.findByTestId("vuln-badge");
    await openMore();
    expect(await screen.findByRole("menuitem", { name: "Scan now" })).toBeTruthy();
  });
});

describe("image page states", () => {
  it("replaces the page with This image is gone when no node has the image", async () => {
    answer = () =>
      Response.json({ type: "image_not_found", title: "x", status: 404 }, { status: 404 });
    renderAt();
    expect(await screen.findByText("This image is gone")).toBeTruthy();
    expect(screen.queryByRole("tab", { name: "Overview" })).toBeNull();
    expect(screen.getByRole("link", { name: "Back to images" })).toBeTruthy();
  });

  it("says it could not load the image, with Retry, when the read fails", async () => {
    let fail = true;
    answer = () =>
      fail ? Response.json({ title: "x", status: 502 }, { status: 502 }) : Response.json(detail());
    renderAt();
    expect(await screen.findByText(/Couldn't load aaaaaaaaaaaa/)).toBeTruthy();
    fail = false;
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(await screen.findByRole("heading", { level: 2, name: "nginx:1.27" })).toBeTruthy();
  });

  it("shows No permission to a caller without images.read", async () => {
    me = makeMe({ envs: {} });
    renderAt();
    await waitFor(() =>
      expect(screen.queryByRole("heading", { level: 2, name: "nginx:1.27" })).toBeNull(),
    );
    expect(sent.some((s) => s.path === `/api/env/${ENV}/images/${ID}`)).toBe(false);
  });
});

describe("image Inspect tab", () => {
  it("is a tab beside Overview and shows the document with the masking alert", async () => {
    const router = renderAt(`${PAGE}?node=n1`);
    const tab = await screen.findByRole("tab", { name: "Inspect" });
    expect(screen.getByRole("tab", { name: "Overview" })).toBeTruthy();
    fireEvent.click(tab);
    await waitFor(() =>
      expect(decodeURIComponent(router.state.location.pathname)).toBe(
        `/env/${ENV}/images/${ID}/inspect`,
      ),
    );
    expect(router.state.location.search).toMatchObject({ node: "n1" });
    const doc = await screen.findByRole("region", { name: /nginx:1.27/i });
    expect(doc.textContent).toContain("API_KEY=<hidden>");
    expect(
      screen.getByText(
        "Environment variable values, commands and secret-looking label values are hidden. Needs the reveal secrets permission to show them.",
      ),
    ).toBeTruthy();
    expect(
      sent.some(
        (s) => s.path === `/api/env/${ENV}/images/${ID}/inspect` && s.search === "?node=n1",
      ),
    ).toBe(true);
  });

  it("shows no alert when nothing was hidden", async () => {
    inspectAnswer = () => Response.json({ masked: false, inspect: { Id: ID } });
    renderAt(`${PAGE}/inspect`);
    await screen.findByRole("region", { name: /nginx:1.27/i });
    expect(screen.queryByText(/secret-looking label values are hidden/)).toBeNull();
  });

  it("says it could not load the inspect output, with Retry", async () => {
    let fail = true;
    inspectAnswer = () =>
      fail
        ? Response.json({ title: "x", status: 502 }, { status: 502 })
        : Response.json({ masked: false, inspect: { Id: ID } });
    renderAt(`${PAGE}/inspect`);
    expect(await screen.findByText(/Couldn't load the inspect output of nginx:1.27/)).toBeTruthy();
    fail = false;
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(await screen.findByRole("region", { name: /nginx:1.27/i })).toBeTruthy();
  });
});

describe("image usage line", () => {
  it("says Not in use under the title when nothing uses the image", async () => {
    renderAt();
    expect(await screen.findByText("Not in use")).toBeTruthy();
  });

  it("says what uses it: containers alone off a swarm, both on one", async () => {
    usedByAnswer = () =>
      Response.json({ items: [], usedByContainers: 2, usedByServices: 1, notReporting: [] });
    renderAt();
    expect(await screen.findByText("Used by 2 containers")).toBeTruthy();
    cleanup();
    queryClient.clear();
    envType = "swarm";
    renderAt();
    expect(await screen.findByText("Used by 2 containers, 1 service")).toBeTruthy();
  });

  it("counts a node's containers in the On nodes card, and a dash where the node lacks the image", async () => {
    envType = "swarm";
    answer = () =>
      Response.json(
        detail({
          nodes: [
            { nodeId: "n1", name: "node-1", present: true, names: ["nginx:1.27"] },
            { nodeId: "n2", name: "node-2", present: false, names: [] },
          ],
        }),
      );
    const item = (id: string, name: string) => ({
      kind: "container",
      id,
      name,
      nodeId: "n1",
      node: "node-1",
      state: "running",
      matchedBy: "image_id",
    });
    usedByAnswer = () =>
      Response.json({
        items: [item("c1", "web"), item("c2", "old")],
        usedByContainers: 2,
        usedByServices: 0,
        notReporting: [],
      });
    renderAt();
    const card = await screen.findByRole("region", { name: "On nodes" });
    await waitFor(() => {
      const rows = within(card).getAllByRole("row").slice(1);
      expect(within(rows[0] as HTMLElement).getByText("2")).toBeTruthy();
    });
    const rows = within(card).getAllByRole("row").slice(1);
    expect(within(rows[1] as HTMLElement).getByText("—")).toBeTruthy();
  });

  it("leaves the line out when the read fails, and still shows the page", async () => {
    usedByAnswer = () => Response.json({ title: "x", status: 502 }, { status: 502 });
    renderAt();
    expect(await screen.findByRole("heading", { level: 2, name: "nginx:1.27" })).toBeTruthy();
    expect(screen.queryByText("Not in use")).toBeNull();
  });
});

describe("image Used by tab", () => {
  it("is the second tab and shows what uses the image", async () => {
    usedByAnswer = () =>
      Response.json({
        items: [
          {
            kind: "container",
            id: "c1",
            name: "web",
            nodeId: "n1",
            node: "node-1",
            state: "exited",
            matchedBy: "image_id",
          },
        ],
        usedByContainers: 1,
        usedByServices: 0,
        notReporting: [],
      });
    const router = renderAt(PAGE);
    fireEvent.click(await screen.findByRole("tab", { name: "Used by" }));
    await waitFor(() =>
      expect(decodeURIComponent(router.state.location.pathname)).toBe(
        `/env/${ENV}/images/${ID}/used-by`,
      ),
    );
    expect(await screen.findByRole("link", { name: "Open container web" })).toBeTruthy();
  });
});

describe("image Layers tab", () => {
  it("is a tab between Used by and Inspect and shows the layers", async () => {
    const router = renderAt(PAGE);
    const tabs = (await screen.findAllByRole("tab")).map((tab) => tab.textContent);
    expect(tabs).toEqual(["Overview", "Used by", "Layers", "Tags", "Inspect"]);
    fireEvent.click(screen.getByRole("tab", { name: "Layers" }));
    await waitFor(() =>
      expect(decodeURIComponent(router.state.location.pathname)).toBe(
        `/env/${ENV}/images/${ID}/layers`,
      ),
    );
    expect(await screen.findByRole("table", { name: "Layers" })).toBeTruthy();
    expect(await screen.findByText("RUN build")).toBeTruthy();
  });
});

describe("image Tags tab", () => {
  it("is a tab between Layers and Inspect and shows the tag browser of the image's repository", async () => {
    const router = renderAt(PAGE);
    fireEvent.click(await screen.findByRole("tab", { name: "Tags" }));
    await waitFor(() =>
      expect(decodeURIComponent(router.state.location.pathname)).toBe(
        `/env/${ENV}/images/${ID}/tags`,
      ),
    );
    expect(await screen.findByRole("table", { name: "Tags of library/nginx" })).toBeTruthy();
    expect(
      sent.some((s) => s.path === `/api/env/${ENV}/images/tags` && s.search === "?ref=nginx"),
    ).toBe(true);
  });

  it("says there is no repository to browse for an image with no name", async () => {
    answer = () => Response.json(detail({ names: [], dangling: true }));
    renderAt(`${PAGE}/tags`);
    expect(await screen.findByText("No repository to browse")).toBeTruthy();
  });
});

describe("image page going away", () => {
  it("turns into This image is gone when a later read finds no node with the image", async () => {
    const router = renderAt(PAGE);
    expect(await screen.findByRole("heading", { level: 2, name: "nginx:1.27" })).toBeTruthy();
    answer = () =>
      Response.json({ type: "image_not_found", title: "x", status: 404 }, { status: 404 });
    await queryClient.invalidateQueries({ queryKey: ["env", ENV, "images"] });
    expect(await screen.findByText("This image is gone")).toBeTruthy();
    expect(screen.queryByRole("tab", { name: "Overview" })).toBeNull();
    expect(router.state.location.pathname).toContain("/images/");
  });

  it("turns the Inspect tab into the gone state too, without a reload", async () => {
    renderAt(`${PAGE}/inspect`);
    await screen.findByRole("region", { name: /nginx:1.27/i });
    answer = () =>
      Response.json({ type: "image_not_found", title: "x", status: 404 }, { status: 404 });
    await queryClient.invalidateQueries({ queryKey: ["env", ENV, "images"] });
    expect(await screen.findByText("This image is gone")).toBeTruthy();
  });
});
