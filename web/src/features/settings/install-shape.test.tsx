// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { focusManager, onlineManager, QueryClientProvider, useQuery } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { queryClient } from "@/api/query-client";
import { SELF_UPDATE_KEY } from "@/api/selfupdate";
import { InstallShape } from "@/features/settings/install-shape";
import "@/i18n";
import { settled } from "@/test-settle";

// The section "How TierPlan was installed" of Settings > About (SELF-01; D-02, D-03, D-07, D-08, D-25,
// D-26, D-30, D-50).
// The sentences are the UI spec's, written out in full.

const SOCKET = "/var/run/docker.sock";
const IMAGE = "ghcr.io/ianglennon/tierplan:0.5.0";
// An install that can be updated in one click.
const CAPABLE = { verdict: "yes", reasons: [], partial: false };
// A plain body of its own, so that a field added to the route changes nothing here.
const NOTHING = {
  reason: "",
  socketPath: SOCKET,
  stack: "",
  project: "",
  service: "",
  container: "",
  node: null,
  projectDir: "",
  image: "",
  capability: CAPABLE,
  manual: null,
  noCommand: "up_to_date",
};
const MANAGER = { name: "swarm-01", role: "manager" };
// Each known shape comes with more than its rows show, so that a row too many is seen.
const STACK = {
  ...NOTHING,
  shape: "swarm_stack",
  stack: "infra",
  service: "tierplan",
  container: "infra_tierplan.1.abc",
  node: MANAGER,
  image: IMAGE,
};
const SERVICE = { ...STACK, shape: "swarm_service", service: "tierplan-svc" };
const COMPOSE = {
  ...NOTHING,
  shape: "compose",
  project: "ops",
  service: "tierplan",
  container: "ops-tierplan-1",
  projectDir: "/srv/ops",
  image: IMAGE,
};
const DOCKER_RUN = { ...NOTHING, shape: "docker_run", container: "tierplan", image: IMAGE };

const answer =
  (body: unknown, status = 200) =>
  () =>
    Response.json(body, { status });

let installAnswer: () => Response | Promise<Response>;
let stateAnswer: () => Response;
// The state of an update, of which the section reads only whether there is a button.
const state = (button: string) => answer({ button, inProgress: null, download: null, last: null });
let calls: { method: string; path: string }[];

beforeEach(() => {
  calls = [];
  installAnswer = answer(DOCKER_RUN);
  stateAnswer = state("show");
  queryClient.setDefaultOptions({ queries: { retry: false } });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      calls.push({ method: req.method, path });
      if (path === "/api/settings/install") return installAnswer();
      if (path === "/api/settings/self-update") return stateAnswer();
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  queryClient.clear();
});

function renderSection() {
  return render(
    <QueryClientProvider client={queryClient}>
      <InstallShape />
    </QueryClientProvider>,
  );
}

// Draws the section for an answer and waits for its shape sentence.
async function drawn(body: object, sentence: string) {
  installAnswer = answer(body);
  renderSection();
  await screen.findByText(sentence);
}

const section = () => screen.getByRole("region", { name: "How TierPlan was installed" });
const follows = (a: Node, b: Node) =>
  Boolean(a.compareDocumentPosition(b) & Node.DOCUMENT_POSITION_FOLLOWING);
const facts = () =>
  Array.from(section().querySelectorAll("dt"), (dt) => [
    dt.textContent,
    dt.nextElementSibling?.textContent,
  ]);
// The paragraphs of the block under the description: the shape sentence and, without a shape, its
// reason.
const lines = () =>
  Array.from(section().children[1]?.querySelectorAll("p") ?? [], (p) => p.textContent);

const STACK_SENTENCE = "TierPlan runs as a swarm service from a stack.";
const SERVICE_SENTENCE = "TierPlan runs as a swarm service that isn't part of a stack.";
const COMPOSE_SENTENCE = "TierPlan runs in a Docker Compose project.";
const RUN_SENTENCE = "TierPlan runs as a single container (docker run).";
const UNMANAGED_SENTENCE = "This TierPlan install is unmanaged.";
const UNREADABLE_SENTENCE = "TierPlan couldn't read how it was installed.";
const GENERAL_REASON = "The read didn't finish. The server log has the error.";

describe("How TierPlan was installed: a known shape", () => {
  it.each([
    {
      name: "a swarm stack",
      body: STACK,
      sentence: STACK_SENTENCE,
      rows: [
        ["Stack", "infra"],
        ["Service", "tierplan"],
        ["Node", "swarm-01 (manager)"],
        ["Image", IMAGE],
      ],
    },
    {
      name: "a swarm service made by hand",
      body: SERVICE,
      sentence: SERVICE_SENTENCE,
      rows: [
        ["Service", "tierplan-svc"],
        ["Node", "swarm-01 (manager)"],
        ["Image", IMAGE],
      ],
    },
    {
      name: "a compose project",
      body: COMPOSE,
      sentence: COMPOSE_SENTENCE,
      rows: [
        ["Project", "ops"],
        ["Service", "tierplan"],
        ["Project folder", "/srv/ops"],
        ["Image", IMAGE],
      ],
    },
    {
      name: "docker run",
      body: DOCKER_RUN,
      sentence: RUN_SENTENCE,
      rows: [
        ["Container", "tierplan"],
        ["Image", IMAGE],
      ],
    },
  ])("says $name, with its facts in order", async ({ body, sentence, rows }) => {
    await drawn(body, sentence);
    expect(lines()).toEqual([sentence]);
    expect(facts()).toEqual(rows);
    // Nothing here changes anything, and there is no update button (D-09).
    expect(within(section()).queryByRole("button")).toBeNull();
    expect(screen.getByRole("heading", { name: "How TierPlan was installed" }).tagName).toBe("H2");
    expect(section().id).toBe("install");
    expect(section().textContent).toContain(
      "Read from TierPlan's own container. Nothing on the host is changed.",
    );
  });

  it("leaves the folder row out for a compose project without one", async () => {
    await drawn({ ...COMPOSE, projectDir: "" }, COMPOSE_SENTENCE);
    expect(facts().map(([name]) => name)).toEqual(["Project", "Service", "Image"]);
  });

  it("leaves the node row out when the node is not known", async () => {
    await drawn({ ...STACK, node: null }, STACK_SENTENCE);
    expect(facts().map(([name]) => name)).toEqual(["Stack", "Service", "Image"]);
  });

  it.each([
    ["manager", "swarm-01 (manager)"],
    ["worker", "swarm-01 (worker)"],
    ["leader", "swarm-01"],
    ["", "swarm-01"],
  ])("names a node with the role %j as %j", async (role, value) => {
    await drawn({ ...STACK, node: { name: "swarm-01", role } }, STACK_SENTENCE);
    expect(facts()).toContainEqual(["Node", value]);
  });
});

describe("How TierPlan was installed: no shape", () => {
  it.each([
    ["not_in_container", "TierPlan isn't running in a container."],
    [
      "no_socket",
      `There's no Docker socket at ${SOCKET}, so TierPlan can't find its own container.`,
    ],
    [
      "container_unknown",
      `The Docker engine at ${SOCKET} doesn't know TierPlan's container. This happens when the socket belongs to another engine, when TierPlan shares another container's network, or under Kubernetes or Podman.`,
    ],
  ])("says an install is unmanaged because of %s", async (reason, line) => {
    await drawn({ ...NOTHING, shape: "unmanaged", reason }, UNMANAGED_SENTENCE);
    expect(lines()).toEqual([UNMANAGED_SENTENCE, line]);
    expect(section().querySelector("dl")).toBeNull();
    expect(within(section()).queryByRole("button")).toBeNull();
  });

  it.each([
    ["engine_unreachable", "The Docker engine didn't answer."],
    [
      "socket_refused",
      "Access to the Docker socket was refused. Check that TierPlan's user can use the socket, and that a socket proxy allows reading containers.",
    ],
    ["read_failed", GENERAL_REASON],
    ["a_code_from_a_newer_server", GENERAL_REASON],
  ])("says the install could not be read because of %s", async (reason, line) => {
    // Whatever else the answer carries, nothing is shown of a shape that was not read (D-03).
    await drawn(
      { ...NOTHING, shape: "unreadable", reason, container: "tierplan", image: IMAGE },
      UNREADABLE_SENTENCE,
    );
    expect(lines()).toEqual([UNREADABLE_SENTENCE, line]);
    expect(section().querySelector("dl")).toBeNull();
    expect(section().textContent).not.toMatch(/unmanaged|TierPlan runs/i);
  });

  it("draws a shape it has no words for as one that could not be read", async () => {
    await drawn(
      { ...DOCKER_RUN, shape: "kubernetes", reason: "engine_unreachable" },
      UNREADABLE_SENTENCE,
    );
    expect(lines()).toEqual([UNREADABLE_SENTENCE, GENERAL_REASON]);
    expect(section().querySelector("dl")).toBeNull();
    expect(section().textContent).not.toContain("kubernetes");
  });
});

describe("How TierPlan was installed: loading and long content", () => {
  it("is busy with a status text while the first read is out", () => {
    installAnswer = () => new Promise(() => {});
    renderSection();
    expect(screen.getByRole("heading", { name: "How TierPlan was installed" })).toBeTruthy();
    expect(section().textContent).toContain(
      "Read from TierPlan's own container. Nothing on the host is changed.",
    );
    const busy = section().querySelector('[aria-busy="true"]') as HTMLElement;
    expect(within(busy).getByRole("status").textContent).toBe("Loading the install details…");
    expect(busy.querySelectorAll('[data-slot="skeleton"]')).toHaveLength(3);
    expect(section().querySelector("dl")).toBeNull();
    expect(lines()).toEqual([]);
  });

  it("shows a long name and a long image reference whole, and wraps them", async () => {
    const container = "n".repeat(255);
    const image = `ghcr.io/ianglennon/tierplan@sha256:${"0123456789abcdef".repeat(4)}`;
    await drawn({ ...DOCKER_RUN, container, image }, RUN_SENTENCE);
    expect(screen.getByText(container).className).toContain("wrap-anywhere");
    const shown = screen.getByText(image);
    expect(shown.className).toContain("break-all");
    expect(shown.className).toContain("font-mono");
    expect(shown.className).toContain("text-xs");
    expect(section().querySelector("[title], .truncate, .line-clamp-1")).toBeNull();
  });

  it("shows a name that looks like HTML as text", async () => {
    const project = '<img src=x onerror="alert(1)">';
    await drawn({ ...COMPOSE, project, projectDir: "<script>alert(2)</script>" }, COMPOSE_SENTENCE);
    expect(facts()[0]).toEqual(["Project", project]);
    expect(facts()[2]).toEqual(["Project folder", "<script>alert(2)</script>"]);
    expect(section().querySelector("img, script")).toBeNull();
  });
});

const LOAD_FAILED = "Couldn't load how TierPlan was installed.";
const RETRY = "Try again: read how TierPlan was installed";
const ANNOUNCE_READING = "Reading the install details…";
const ANNOUNCE_READ = `Install details read. ${RUN_SENTENCE}`;
const UNREADABLE = { ...NOTHING, shape: "unreadable", reason: "engine_unreachable" };

const failing = () =>
  Response.json(
    { status: 500 },
    { status: 500, headers: { "Content-Type": "application/problem+json" } },
  );
// An answer the test gives when it chooses to.
function held() {
  let give: (response: Response) => void = () => {};
  const promise = new Promise<Response>((resolve) => {
    give = resolve;
  });
  return { answer: () => promise, give: (response: Response) => act(async () => give(response)) };
}

const reads = () => calls.filter((c) => c.path === "/api/settings/install").length;
const heading = () => screen.getByRole("heading", { name: "How TierPlan was installed" });
const announced = () => section().querySelector('[role="status"][aria-live="polite"]')?.textContent;
const retryButton = () => screen.getByRole("button", { name: RETRY });
// A read that nobody asked for with a press, as the one after a release change will be.
const readAgain = () => act(() => queryClient.invalidateQueries({ queryKey: SELF_UPDATE_KEY }));

async function failed() {
  installAnswer = failing;
  renderSection();
  await screen.findByText(LOAD_FAILED);
}

// Presses the button that has the focus and waits for it to say that it is reading.
async function pressRetry() {
  const button = retryButton();
  button.focus();
  fireEvent.click(button);
  fireEvent.click(button);
  await waitFor(() => expect(button.textContent).toBe("Reading…"));
  return button;
}

describe("How TierPlan was installed: a read that fails", () => {
  it("shows an alert with Try again in place of the content", async () => {
    await failed();
    expect(within(section()).getByRole("alert").textContent).toContain(LOAD_FAILED);
    expect(retryButton().textContent).toBe("Try again");
    expect(retryButton().className).toContain("h-11");
    expect(retryButton().className).toContain("md:h-8");
    expect(heading()).toBeTruthy();
    expect(section().textContent).toContain(
      "Read from TierPlan's own container. Nothing on the host is changed.",
    );
    expect(section().querySelector("dl")).toBeNull();
    // Nothing is announced and no focus is moved on a load: the alert announces itself.
    expect(announced()).toBe("");
    expect(document.activeElement).toBe(document.body);
  });

  it("reads once on Try again, keeps the focus while it does, and then hands it to the heading", async () => {
    await failed();
    const next = held();
    installAnswer = next.answer;
    const button = await pressRetry();
    expect(button.getAttribute("aria-disabled")).toBe("true");
    expect(button.hasAttribute("disabled")).toBe(false);
    expect(button.querySelector("svg")?.getAttribute("aria-hidden")).toBe("true");
    expect(document.activeElement).toBe(button);
    expect(announced()).toBe(ANNOUNCE_READING);
    await waitFor(() => expect(reads()).toBe(2));
    fireEvent.click(button);

    await next.give(Response.json(DOCKER_RUN));
    await screen.findByText(RUN_SENTENCE);
    await act(() => settled(queryClient));
    expect(reads()).toBe(2);
    expect(within(section()).queryByRole("button")).toBeNull();
    expect(within(section()).queryByRole("alert")).toBeNull();
    expect(document.activeElement).toBe(heading());
    await waitFor(() => expect(announced()).toBe(ANNOUNCE_READ));
  });

  it("keeps the alert and the focus when the read fails again, and clears the announcement", async () => {
    await failed();
    const next = held();
    installAnswer = next.answer;
    const button = await pressRetry();
    await next.give(failing());
    await waitFor(() => expect(button.textContent).toBe("Try again"));
    expect(screen.getByText(LOAD_FAILED)).toBeTruthy();
    expect(button.getAttribute("aria-disabled")).toBeNull();
    expect(document.activeElement).toBe(button);
    await waitFor(() => expect(announced()).toBe(""));
  });

  it("leaves the focus where the person put it while the read was out", async () => {
    await failed();
    const next = held();
    installAnswer = next.answer;
    await pressRetry();
    const elsewhere = document.body.appendChild(document.createElement("button"));
    elsewhere.focus();
    await next.give(Response.json(DOCKER_RUN));
    await screen.findByText(RUN_SENTENCE);
    expect(document.activeElement).toBe(elsewhere);
    elsewhere.remove();
  });

  it("takes a shape away when a later read of it fails, without announcing anything", async () => {
    await drawn(DOCKER_RUN, RUN_SENTENCE);
    installAnswer = failing;
    await readAgain();
    await screen.findByText(LOAD_FAILED);
    expect(screen.queryByText(RUN_SENTENCE)).toBeNull();
    expect(section().querySelector("dl")).toBeNull();
    expect(announced()).toBe("");

    // And Try again brings it back.
    installAnswer = answer(DOCKER_RUN);
    await pressRetry();
    await screen.findByText(RUN_SENTENCE);
    expect(screen.queryByText(LOAD_FAILED)).toBeNull();
    expect(document.activeElement).toBe(heading());
  });
});

describe("How TierPlan was installed: Try again where the shape could not be read", () => {
  it("is under the reason, and hands the focus to the heading once the install is read", async () => {
    await drawn(UNREADABLE, UNREADABLE_SENTENCE);
    expect(within(section()).queryByRole("alert")).toBeNull();
    const next = held();
    installAnswer = next.answer;
    const button = await pressRetry();
    expect(button.getAttribute("aria-disabled")).toBe("true");
    expect(document.activeElement).toBe(button);
    // The old content stays while the read is out.
    expect(screen.getByText(UNREADABLE_SENTENCE)).toBeTruthy();
    await next.give(Response.json(DOCKER_RUN));
    await screen.findByText(RUN_SENTENCE);
    expect(within(section()).queryByRole("button")).toBeNull();
    expect(document.activeElement).toBe(heading());
    await waitFor(() => expect(announced()).toBe(ANNOUNCE_READ));
  });

  it("announces the same answer again, and keeps the focus on the button", async () => {
    await drawn(UNREADABLE, UNREADABLE_SENTENCE);
    const next = held();
    installAnswer = next.answer;
    const button = await pressRetry();
    await next.give(Response.json(UNREADABLE));
    await waitFor(() => expect(announced()).toBe(`Install details read. ${UNREADABLE_SENTENCE}`));
    expect(button.textContent).toBe("Try again");
    expect(document.activeElement).toBe(button);
  });

  it("gives way to the alert when the read fails, with the focus on the heading", async () => {
    await drawn(UNREADABLE, UNREADABLE_SENTENCE);
    installAnswer = failing;
    await pressRetry();
    await screen.findByText(LOAD_FAILED);
    expect(screen.queryByText(UNREADABLE_SENTENCE)).toBeNull();
    expect(document.activeElement).toBe(heading());
    await waitFor(() => expect(announced()).toBe(""));
  });

  it("reads everything the server says about its own update, the readiness too", async () => {
    const readiness = vi.fn(async () => "ready");
    function Readiness() {
      useQuery({ queryKey: [...SELF_UPDATE_KEY, "readiness"], queryFn: readiness });
      return null;
    }
    installAnswer = answer(UNREADABLE);
    render(
      <QueryClientProvider client={queryClient}>
        <InstallShape />
        <Readiness />
      </QueryClientProvider>,
    );
    await screen.findByText(UNREADABLE_SENTENCE);
    await act(() => settled(queryClient));
    expect(readiness).toHaveBeenCalledTimes(1);
    fireEvent.click(retryButton());
    await waitFor(() => expect(readiness).toHaveBeenCalledTimes(2));
    await act(() => settled(queryClient));
    expect(reads()).toBe(2);
  });

  // The press reads the readiness too, which can take much longer: the button must not stay deaf to a
  // second press while it looks idle (IN-C1).
  it("takes another press once the install is read, while the readiness is still out", async () => {
    const slow = held();
    let asked = 0;
    function Readiness() {
      useQuery({
        queryKey: [...SELF_UPDATE_KEY, "readiness"],
        queryFn: () => (++asked === 1 ? "ready" : slow.answer().then(() => "ready")),
      });
      return null;
    }
    installAnswer = answer(UNREADABLE);
    render(
      <QueryClientProvider client={queryClient}>
        <InstallShape />
        <Readiness />
      </QueryClientProvider>,
    );
    await screen.findByText(UNREADABLE_SENTENCE);
    await act(() => settled(queryClient));
    fireEvent.click(retryButton());
    await waitFor(() => expect(announced()).toBe(`Install details read. ${UNREADABLE_SENTENCE}`));
    expect(retryButton().textContent).toBe("Try again");
    fireEvent.click(retryButton());
    await waitFor(() => expect(reads()).toBe(3));
    await slow.give(new Response());
    await act(() => settled(queryClient));
  });
});

describe("How TierPlan was installed: when it is read", () => {
  it("announces nothing and moves no focus on a load or on a read nobody pressed for", async () => {
    await drawn(DOCKER_RUN, RUN_SENTENCE);
    expect(announced()).toBe("");
    installAnswer = answer(COMPOSE);
    await readAgain();
    await screen.findByText(COMPOSE_SENTENCE);
    expect(announced()).toBe("");
    expect(document.activeElement).toBe(document.body);
  });

  it("does not read again on a window focus or a reconnect", async () => {
    await drawn(DOCKER_RUN, RUN_SENTENCE);
    await act(async () => {
      focusManager.setFocused(false);
      focusManager.setFocused(true);
      window.dispatchEvent(new Event("visibilitychange"));
      window.dispatchEvent(new Event("focus"));
      onlineManager.setOnline(false);
      onlineManager.setOnline(true);
    });
    await act(() => settled(queryClient));
    expect(reads()).toBe(1);
    focusManager.setFocused(undefined);
  });
});

const YES = "This install supports one-click updates.";
const NO = "This install doesn't support one-click updates.";
const UNKNOWN = "TierPlan can't tell whether this install supports one-click updates.";
const NOT_READ = "Part of the install couldn't be read.";
const MAY_BE_MORE = "Part of the install couldn't be read, so there may be more reasons.";
const WORKER = "A worker can't read the service, so there may be other reasons about the service.";
const BY_HAND = "You can still update it by hand, with the steps below.";
const NOT_IN_PLACE =
  "It can't be updated in place. To move to v0.5.0, start a new install and restore a backup into it, as below.";
// The words of either line under a refusal.
const UPDATE_LINES = /update it by hand|updated in place/;

// A manual of one block, with no steps: the line under a refusal hangs on the block alone.
const manualOf = (block: string) => ({
  version: "v0.5.0",
  skipped: false,
  block,
  steps: [],
  oldName: "",
  restartPolicy: "",
  scaleDown: "",
  scaleUp: "",
  missingEnv: [],
  missingOptions: [],
  dataDir: "/data",
  fileService: "",
});

const reason = (code: string, over: { node?: string; dir?: string; path?: string } = {}) => ({
  code,
  node: "",
  dir: "",
  path: "",
  ...over,
});
const refused = (reasons: ReturnType<typeof reason>[], partial = false) => ({
  verdict: "no",
  reasons,
  partial,
});
const UNKNOWN_VERDICT = { verdict: "unknown", reasons: [], partial: true };

const items = () =>
  within(section())
    .queryAllByRole("listitem")
    .map((li) => Array.from(li.querySelectorAll("p"), (p) => p.textContent));
const text = () => section().textContent ?? "";

// The words of every reason: the eight codes of the server, unmanaged once for each of its three
// reasons. A node, a folder or the socket is named where the sentence says it.
const NO_CONTAINER = "TierPlan can't find its own container to replace.";
const RESTORE = "Take a backup, then restore it into an install with a named volume at /data.";
const CAPABILITY_REASONS = [
  {
    code: "unmanaged",
    body: { shape: "unmanaged", reason: "not_in_container" },
    why: NO_CONTAINER,
    fix: "Run TierPlan from its container image.",
  },
  {
    code: "unmanaged",
    body: { shape: "unmanaged", reason: "no_socket" },
    extra: { path: SOCKET },
    why: NO_CONTAINER,
    fix: `Mount the Docker socket at ${SOCKET}, or set DOCKER_HOST to where it is.`,
  },
  {
    code: "unmanaged",
    body: { shape: "unmanaged", reason: "container_unknown" },
    why: NO_CONTAINER,
    fix: "Run TierPlan as a Docker container, with the socket of the engine that runs it.",
  },
  {
    code: "swarm_worker",
    extra: { node: "swarm-02" },
    why: "TierPlan runs on swarm-02, a swarm worker. Only a manager can update a service.",
    fix: "To move it, take a backup and restore it into a service pinned to a manager.",
  },
  {
    code: "swarm_replicas",
    why: "The service doesn't run exactly one replica. TierPlan's database allows one writer.",
    fix: "Run it as a replicated service with 1 replica.",
  },
  {
    code: "swarm_not_pinned",
    extra: { node: "swarm-01" },
    why: "The service isn't pinned to the node that holds its data. Swarm could start it on another node with an empty volume.",
    fix: "Add a placement constraint that names this node alone, such as node.hostname == swarm-01.",
  },
  {
    code: "other_user",
    why: "TierPlan runs as another user than 1000. The container that would replace it runs as user 1000 and couldn't read its files.",
    fix: "Stop TierPlan, give everything in its data directory to user 1000 (chown -R 1000:1000), then start it again without --user, or without user: in its compose or stack file.",
  },
  {
    code: "auto_remove",
    extra: { dir: "/data" },
    why: "The container was started with --rm, so stopping it deletes it. There would be no way back.",
    fix: "Take a backup, then start TierPlan again without --rm, with /data on a named volume.",
  },
  {
    code: "data_not_mounted",
    extra: { dir: "/data" },
    why: "The data directory /data isn't on a volume or a bind mount. A new container would start empty.",
    fix: RESTORE,
  },
  {
    code: "data_tmpfs",
    extra: { dir: "/data" },
    why: "The data directory /data is in memory (tmpfs or ramfs). A new container would start empty.",
    fix: RESTORE,
  },
  {
    code: "data_anonymous",
    extra: { dir: "/data" },
    why: "The data directory /data is on an anonymous volume, which is easy to lose.",
    fix: RESTORE,
  },
  {
    code: "data_not_local",
    extra: { dir: "/data" },
    why: "The data directory /data is on a network volume, such as NFS, or on another volume driver. A one-click update on a swarm needs it to stay on one node.",
    fix: "Update by hand. For one click, take a backup and restore it into a service whose data is on a plain local volume or a bind mount.",
  },
];

describe("How TierPlan was installed: one-click update", () => {
  it("says that an install supports it, with no list and nothing under it", async () => {
    await drawn(DOCKER_RUN, RUN_SENTENCE);
    expect(screen.getByRole("heading", { name: "One-click update" }).tagName).toBe("H3");
    expect(screen.getByText(YES).className).toContain("font-semibold");
    expect(within(section()).queryByRole("list")).toBeNull();
    expect(text()).not.toMatch(UPDATE_LINES);
    expect(text()).not.toContain("couldn't be read");
    expect(within(section()).queryByRole("button")).toBeNull();
  });

  it.each(CAPABILITY_REASONS)(
    "says why and what to do for $code $body.reason",
    async ({ code, body, extra, why, fix }) => {
      const shape = body ? { ...NOTHING, ...body } : STACK;
      await drawn({ ...shape, capability: refused([reason(code, extra)]) }, NO);
      expect(items()).toEqual([[why, fix]]);
      const [, muted] = Array.from(within(section()).getByRole("listitem").querySelectorAll("p"));
      expect(muted?.className).toContain("text-muted-foreground");
    },
  );

  it("has words for each of the ten codes of the server", () => {
    expect(new Set(CAPABILITY_REASONS.map((c) => c.code))).toEqual(
      new Set([
        "unmanaged",
        "swarm_worker",
        "swarm_replicas",
        "swarm_not_pinned",
        "other_user",
        "auto_remove",
        "data_not_mounted",
        "data_tmpfs",
        "data_anonymous",
        "data_not_local",
      ]),
    );
  });

  it("lists every reason in the server's order, then says that it can be updated by hand", async () => {
    const reasons = [
      reason("swarm_not_pinned", { node: "swarm-01" }),
      reason("swarm_replicas"),
      reason("data_tmpfs", { dir: "/data" }),
    ];
    await drawn({ ...STACK, capability: refused(reasons), manual: manualOf("update") }, NO);
    expect(items().map(([why]) => why?.slice(0, 26))).toEqual([
      "The service isn't pinned t",
      "The service doesn't run ex",
      "The data directory /data i",
    ]);
    // The first list is the reasons; the steps of the manual have one of their own.
    const [list] = within(section()).getAllByRole("list") as [HTMLElement];
    expect(list.tagName).toBe("UL");
    expect(follows(list, screen.getByText(BY_HAND))).toBe(true);
    expect(text()).not.toContain("couldn't be read");
    expect(text()).not.toContain(WORKER);
    // A refusal is text: no alert, no icon, and nothing to press (D-09).
    expect(within(section()).queryByRole("alert")).toBeNull();
    expect(list.querySelector("svg")).toBeNull();
    expect(within(section()).queryByRole("button")).toBeNull();
  });

  it("says of data on a network volume why, what to do and that it can be done by hand", async () => {
    const dir = `/${"d".repeat(255)}`;
    const capability = refused([reason("data_not_local", { dir })]);
    await drawn({ ...STACK, capability, manual: manualOf("update") }, NO);
    const item = within(section()).getAllByRole("listitem")[0] as HTMLElement;
    expect(item.className).toContain("wrap-anywhere");
    const shown = within(item).getByText(dir);
    expect(shown.tagName).toBe("CODE");
    expect(shown.className).toContain("break-all");
    expect(follows(item, screen.getByText(BY_HAND))).toBe(true);
  });

  it("says that there may be more reasons when part of the install could not be read", async () => {
    const capability = refused([reason("swarm_replicas")], true);
    await drawn({ ...STACK, capability, manual: manualOf("update") }, NO);
    expect(screen.getByText(MAY_BE_MORE)).toBeTruthy();
    expect(screen.getByText(BY_HAND)).toBeTruthy();
    expect(within(section()).queryByRole("button")).toBeNull();
  });

  // Only where there are steps to update with does the page say that it can be done by hand (WR-C2).
  it.each([
    ["the steps of an update", manualOf("update"), BY_HAND],
    ["the steps of a new install", manualOf("fresh_install"), NOT_IN_PLACE],
    ["only the image", manualOf("image_only"), null],
    ["a block of a newer server", manualOf("later"), null],
    ["no manual command", null, null],
  ])("says under a refusal what there is with %s", async (_what, manual, line) => {
    const capability = refused([reason("data_tmpfs", { dir: "/data" })]);
    await drawn({ ...DOCKER_RUN, capability, manual, noCommand: "up_to_date" }, NO);
    if (line === null) expect(text()).not.toMatch(UPDATE_LINES);
    else expect(screen.getByText(line)).toBeTruthy();
    expect(text().match(new RegExp(UPDATE_LINES, "g")) ?? []).toHaveLength(line ? 1 : 0);
    expect(text()).not.toContain("settings.");
  });

  it("says on a worker that there may be other reasons about the service (D-50)", async () => {
    const capability = refused([reason("swarm_worker", { node: "swarm-02" })]);
    await drawn({ ...STACK, capability }, NO);
    expect(screen.getByText(WORKER)).toBeTruthy();
  });

  it("can't tell when nothing speaks against it but not everything was read", async () => {
    await drawn({ ...STACK, capability: UNKNOWN_VERDICT }, UNKNOWN);
    expect(screen.getByText(NOT_READ)).toBeTruthy();
    expect(within(section()).queryByRole("list")).toBeNull();
    expect(text()).not.toMatch(UPDATE_LINES);
    const next = held();
    installAnswer = next.answer;
    const button = await pressRetry();
    expect(document.activeElement).toBe(button);
    await next.give(Response.json(STACK));
    await screen.findByText(YES);
    expect(within(section()).queryByRole("button")).toBeNull();
    expect(document.activeElement).toBe(heading());
  });

  it("can't tell for a verdict it has no words for", async () => {
    await drawn({ ...STACK, capability: { ...CAPABLE, verdict: "later" } }, UNKNOWN);
    expect(text()).not.toContain("later");
  });

  it("offers one Try again in a section whose shape could not be read", async () => {
    await drawn({ ...UNREADABLE, capability: UNKNOWN_VERDICT }, UNKNOWN);
    expect(screen.getByText(NOT_READ)).toBeTruthy();
    expect(within(section()).getAllByRole("button")).toHaveLength(1);
    expect(retryButton()).toBeTruthy();
  });

  it.each([
    ["a code from a newer server", "a_new_code", STACK],
    ["unmanaged for a reason it does not know", "unmanaged", { ...NOTHING, shape: "unmanaged" }],
  ])("gives the general reason for %s", async (_what, code, body) => {
    await drawn({ ...body, capability: refused([reason(code)]) }, NO);
    expect(items()).toEqual([
      [`TierPlan found a reason it has no words for (${code}).`, "See the upgrade guide."],
    ]);
    expect(text()).not.toContain("settings.");
  });
});

// An install that could be updated in one click, of a shape that this version does not update so
// (D-73).
describe("How TierPlan was installed: a shape this version can't update in one click", () => {
  const YES_NOT_YET =
    "This install can be updated in one click, but not yet by this version of TierPlan.";

  it.each([
    ["a swarm stack", STACK, STACK_SENTENCE],
    ["a compose project", COMPOSE, COMPOSE_SENTENCE],
  ])("says so of %s, in place of the plain yes", async (_what, body, sentence) => {
    stateAnswer = state("unsupported_shape");
    await drawn(body, sentence);
    const line = await screen.findByText(YES_NOT_YET);
    expect(line.className).toContain("font-semibold");
    expect(screen.queryByText(YES)).toBeNull();
    expect(within(section()).queryByRole("button")).toBeNull();
  });

  it.each([
    ["a button shows", state("show")],
    ["the button is hidden", state("hidden")],
    ["the state could not be read", answer({}, 500)],
  ])("says the plain yes when %s", async (_what, given) => {
    stateAnswer = given;
    await drawn(DOCKER_RUN, RUN_SENTENCE);
    await act(() => settled(queryClient));
    expect(screen.getByText(YES)).toBeTruthy();
    expect(screen.queryByText(YES_NOT_YET)).toBeNull();
  });

  it.each([
    ["no", refused([reason("data_tmpfs", { dir: "/data" })]), NO],
    ["unknown", UNKNOWN_VERDICT, UNKNOWN],
  ])("leaves a verdict of %s as it is", async (_what, capability, sentence) => {
    stateAnswer = state("unsupported_shape");
    await drawn({ ...STACK, capability }, STACK_SENTENCE);
    await act(() => settled(queryClient));
    expect(screen.getByText(sentence)).toBeTruthy();
    expect(screen.queryByText(YES_NOT_YET)).toBeNull();
  });
});
