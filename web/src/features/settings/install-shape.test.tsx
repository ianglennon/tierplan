// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { queryClient } from "@/api/query-client";
import { InstallShape } from "@/features/settings/install-shape";
import "@/i18n";

// The section "How TierPlan was installed" of Settings > About (SELF-01; D-02, D-03, D-26, D-30).
// The sentences are the UI spec's, written out in full.

const SOCKET = "/var/run/docker.sock";
const IMAGE = "ghcr.io/ianglennon/tierplan:0.5.0";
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
let calls: { method: string; path: string }[];

beforeEach(() => {
  calls = [];
  installAnswer = answer(DOCKER_RUN);
  queryClient.setDefaultOptions({ queries: { retry: false } });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      calls.push({ method: req.method, path });
      if (path === "/api/settings/install") return installAnswer();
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
const facts = () =>
  Array.from(section().querySelectorAll("dt"), (dt) => [
    dt.textContent,
    dt.nextElementSibling?.textContent,
  ]);
// Every paragraph under the description: the shape sentence and, without a shape, its reason.
const lines = () => Array.from(section().querySelectorAll("p"), (p) => p.textContent).slice(1);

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
