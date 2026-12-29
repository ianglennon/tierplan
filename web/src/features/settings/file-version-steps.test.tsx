// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import {
  createMemoryHistory,
  createRootRoute,
  createRouter,
  RouterProvider,
} from "@tanstack/react-router";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import type { InstallInfo } from "@/api/selfupdate";
import { FileVersionSteps } from "@/features/settings/file-version-steps";
import { InstallSteps } from "@/features/settings/install-steps";
import "@/i18n";

// The lines and commands that correct the person's compose or stack file (SELF-07; D-31, D-54; the
// UI spec's screen 3, items 3 to 5). The lines and commands are made up here: the page shows what
// the server sends and builds none.

type FileImage = NonNullable<InstallInfo["fileImage"]>;

const DIGEST = `sha256:${"0123456789abcdef".repeat(4)}`;
const PROPOSED = "image: ghcr.io/ianglennon/tierplan:0.5";
const EXACT = `image: ghcr.io/ianglennon/tierplan:0.5.1@${DIGEST}`;
// Two spaces in a value, quotes and a dollar sign: what a copy must keep as it is.
const PULL = "docker compose -p ops -f '/srv/two  spaces/$x.yaml' pull tierplan";
const UP = "docker compose -p ops up -d --no-deps tierplan";
const DEPLOY = "docker stack deploy -c STACK_FILE infra";

const file = (over: Partial<FileImage> = {}): FileImage => ({
  kind: "compose",
  state: "older",
  reason: "",
  image: "ghcr.io/ianglennon/tierplan:0.4",
  named: "0.4",
  running: "v0.5.1",
  minor: "0.5",
  proposedLine: PROPOSED,
  exactLine: EXACT,
  service: "tierplan",
  paths: [],
  steps: [
    { kind: "compose_pull", command: PULL },
    { kind: "compose_up", command: UP },
  ],
  withheld: "",
  ...over,
});
const stack = (over: Partial<FileImage> = {}) =>
  file({ kind: "stack", steps: [{ kind: "stack_deploy", command: DEPLOY }], ...over });

const VARIABLE =
  // biome-ignore lint/suspicious/noTemplateCurlyInString: the sentence names a variable of a compose file
  "If the file takes the version from a variable, such as ${TIERPLAN_VERSION}, change the variable instead.";
const OR_EXACT = "Or, to stay on exactly v0.5.1, use this line:";
const CHANGE_ONLY = "Change only the image line of the tierplan service.";
const RESTARTS = "TierPlan restarts, so this page is unavailable for a short time.";
const STACK_BEFORE =
  "Replace STACK_FILE with the path of your stack file. Keep the update order at stop-first, so two TierPlans never share the database.";
const NO_COMMANDS =
  "TierPlan can't write the commands for this install. Use the ones in the upgrade guide.";
const MINOR =
  "With the 0.5 line, this restarts TierPlan once, on v0.5.1 or a newer 0.5 patch release.";
const GOES =
  "This warning goes once the corrected file has been applied. Reload this page to check.";
const LINK = "When your file names an older version (opens in a new tab)";
// The name's space before the words that only a screen reader gets is dropped by jsdom's naming.
const LINK_NAME = /^When your file names an older version ?\(opens in a new tab\)$/;
const GUIDE =
  "https://github.com/ianglennon/tierplan/blob/main/docs/upgrade.md#when-your-file-names-an-older-version";
const CODE = "[code]";

// Draws inside a router, which the manual steps beside need for their links.
async function renderInRouter(node: () => React.ReactNode) {
  const router = createRouter({
    routeTree: createRootRoute({ component: () => <div data-testid="page">{node()}</div> }),
    history: createMemoryHistory({ initialEntries: ["/"] }),
  });
  render(<RouterProvider router={router} />);
  await screen.findByTestId("page");
}

async function draw(body: FileImage) {
  await renderInRouter(() => (
    <FileVersionSteps file={body} kind={body.kind as "compose" | "stack"} />
  ));
}

const root = () => screen.getByTestId("page");
const items = () => Array.from(root().querySelectorAll("ol > li"));
// What a step shows, in the order it is read: its paragraphs, and CODE for each block to copy.
const outline = (item: Element) =>
  Array.from(item.querySelectorAll("p, pre")).map((el) =>
    el.tagName === "PRE" ? CODE : el.textContent,
  );
const codes = () => Array.from(root().querySelectorAll("pre"), (el) => el.textContent);
const buttons = () =>
  screen.queryAllByRole("button").map((button) => button.getAttribute("aria-label"));
// The paragraphs after the list.
const closing = () => {
  const list = root().querySelector("ol") as HTMLElement;
  return Array.from(root().querySelectorAll("p"))
    .filter((p) => list.compareDocumentPosition(p) === Node.DOCUMENT_POSITION_FOLLOWING)
    .map((p) => p.textContent);
};

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe("the steps that correct the file", () => {
  it("has three steps for compose, in order, with the server's lines and commands", async () => {
    await draw(file());
    expect(screen.getByRole("heading", { level: 3 }).textContent).toBe(
      "Change the file, then apply it",
    );
    expect(
      screen.getByText("Run these where you run Docker Compose for this project."),
    ).toBeTruthy();
    expect(root().querySelector("ol")?.classList.contains("list-decimal")).toBe(true);
    expect(items().map(outline)).toEqual([
      ["Set this image in your compose file", CHANGE_ONLY, CODE, VARIABLE, OR_EXACT, CODE],
      ["Pull the image", CODE],
      ["Apply the file", RESTARTS, CODE],
    ]);
    expect(codes()).toEqual([PROPOSED, EXACT, PULL, UP]);
    expect(buttons()).toEqual([
      "Copy the corrected image line",
      "Copy the exact image line",
      "Copy the pull command for the corrected file",
      "Copy the up command for the corrected file",
    ]);
  });

  it("has two steps for a stack", async () => {
    await draw(stack());
    expect(screen.getByText("Run the deploy on a manager.")).toBeTruthy();
    expect(items().map(outline)).toEqual([
      ["Set this image in your stack file", CHANGE_ONLY, CODE, VARIABLE, OR_EXACT, CODE],
      ["Deploy the stack", STACK_BEFORE, CODE],
    ]);
    expect(codes()).toEqual([PROPOSED, EXACT, DEPLOY]);
    expect(buttons()).toEqual([
      "Copy the corrected image line",
      "Copy the exact image line",
      "Copy the deploy command for the corrected file",
    ]);
  });

  it.each([
    ["has no digest", "image: ghcr.io/ianglennon/tierplan:0.5.1"],
    ["is not there", ""],
  ])("leaves the exact line out when it %s", async (_what, exactLine) => {
    await draw(file({ exactLine }));
    expect(codes()).toEqual([PROPOSED, PULL, UP]);
    expect(root().textContent).not.toContain("exact");
    expect(closing()).toEqual([MINOR, GOES]);
  });

  it.each([
    ["compose", file(), "With the exact line it restarts once too, on v0.5.1."],
    ["stack", stack(), "With the exact line it stays on v0.5.1."],
  ])("closes the %s steps with what the update does", async (_kind, body, exact) => {
    await draw(body);
    expect(closing()).toEqual([`${MINOR} ${exact}`, GOES]);
  });

  it.each([
    ["compose", file({ steps: [] })],
    ["stack", stack({ steps: [] })],
  ])("has step 1 and the guide without %s commands", async (_kind, body) => {
    await draw(body);
    expect(items()).toHaveLength(1);
    expect(codes()).toEqual([PROPOSED, EXACT]);
    expect(closing()[0]).toBe(NO_COMMANDS);
    expect(root().textContent).not.toMatch(/Run these|Run the deploy/);
    expect(screen.getByRole("link", { name: LINK_NAME })).toBeTruthy();
  });

  it.each([
    [
      "compose",
      "data_lost",
      file({ steps: [], withheld: "data_lost" }),
      "TierPlan writes no command here, because a new container would not have the data. Don't apply the file as it is: see the upgrade guide first.",
    ],
    [
      "stack",
      "data_lost",
      stack({ steps: [], withheld: "data_lost" }),
      "TierPlan writes no command here, because a new task would not have the data. Don't deploy the file as it is: see the upgrade guide first.",
    ],
    [
      "compose",
      "data_unknown",
      file({ steps: [], withheld: "data_unknown" }),
      "TierPlan writes no command here, because it couldn't read the volume that holds the data. Before you apply the file, check that a new container would have the data: see the upgrade guide.",
    ],
    [
      "stack",
      "data_unknown",
      stack({ steps: [], withheld: "data_unknown" }),
      "TierPlan writes no command here, because it couldn't read the volume that holds the data. Before you deploy the file, check that a new task would have the data: see the upgrade guide.",
    ],
  ])(
    "says why the %s commands are withheld (%s), and promises no restart",
    async (_k, _why, body, said) => {
      await draw(body);
      expect(closing()).toEqual([said, GOES]);
      expect(root().textContent).not.toMatch(/restarts|Use the ones in the upgrade guide/);
      expect(codes()).toEqual([PROPOSED, EXACT]);
      expect(screen.getByRole("link", { name: LINK_NAME })).toBeTruthy();
    },
  );

  it("draws a step it has no words for with its command under a general caption", async () => {
    await draw(
      file({
        steps: [
          { kind: "warm_cache", command: "tierplan warm" },
          { kind: "wait", command: "" },
        ],
      }),
    );
    expect(items()).toHaveLength(2);
    expect(outline(items()[1] as Element)).toEqual(["Run this command", CODE]);
    expect(buttons()).toContain("Copy the command of step 2 for the corrected file");
    expect(root().textContent).not.toContain("warm_cache");
  });

  it("links the heading of the upgrade guide, in a new tab, which the name says", async () => {
    await draw(file());
    const link = screen.getByRole("link", { name: LINK_NAME });
    expect(link.textContent).toBe(LINK);
    expect(link.getAttribute("href")).toBe(GUIDE);
    expect(link.getAttribute("target")).toBe("_blank");
    expect(link.getAttribute("rel")).toBe("noopener noreferrer");
    expect(link.className).toContain("max-md:min-h-11");
  });

  it("copies the command as the server wrote it", async () => {
    const writeText = vi.fn(async () => {});
    vi.stubGlobal("navigator", { ...navigator, clipboard: { writeText } });
    await draw(file());
    fireEvent.click(
      screen.getByRole("button", { name: "Copy the pull command for the corrected file" }),
    );
    await waitFor(() => expect(writeText).toHaveBeenCalledWith(PULL));
  });

  // jsdom lays nothing out: this holds the classes that keep a long line inside its block.
  it("scrolls a long command inside its block and wraps a long name", async () => {
    const command = `docker compose -p ops -f /${"a".repeat(400)} pull tierplan`;
    const service = "s".repeat(255);
    await draw(file({ service, steps: [{ kind: "compose_pull", command }] }));
    const pre = Array.from(root().querySelectorAll("pre")).find((p) => p.textContent === command);
    expect(pre?.className).toContain("overflow-x-auto");
    expect(pre?.className).toContain("whitespace-pre");
    expect(pre?.className).toContain("min-w-0");
    const named = within(root()).getByText(service);
    expect(named.className).toContain("break-all");
    for (const el of [root().querySelector("ol"), ...items()]) {
      expect(el?.className).toContain("min-w-0");
    }
    for (let el = pre?.closest("section"); el && el !== root(); el = el.parentElement) {
      if (/\bflex\b/.test(el.className)) expect(el.className).toContain("min-w-0");
    }
    expect(root().querySelector("[title], .truncate")).toBeNull();
  });
});

const manualStep = (kind: string, command: string) => ({ kind, command, network: "", files: [] });

// An install answer with the manual steps of its shape, which stand on the same page.
const installed = (shape: string, kinds: [string, string][]) =>
  ({
    shape,
    reason: "",
    socketPath: "/var/run/docker.sock",
    stack: "",
    project: "ops",
    service: "tierplan",
    container: "tierplan",
    node: null,
    projectDir: "",
    image: "ghcr.io/ianglennon/tierplan:0.5.1",
    capability: { verdict: "yes", reasons: [], partial: false },
    noCommand: "",
    fileImage: null,
    manual: {
      version: "v0.6.0",
      skipped: false,
      block: "update",
      steps: kinds.map(([kind, command]) => manualStep(kind, command)),
      oldName: "",
      restartPolicy: "",
      scaleDown: "x",
      scaleUp: "y",
      missingEnv: [],
      missingOptions: [],
      dataDir: "/data",
      fileService: "tierplan",
    },
  }) as unknown as InstallInfo;

describe("the copy buttons beside those of the manual steps", () => {
  it.each([
    [
      "compose",
      file(),
      installed("compose", [
        ["backup", "backup"],
        ["edit_image", "image: x:0.6"],
        ["compose_pull", "pull x"],
        ["compose_up", "up x"],
        ["logs", "logs x"],
      ]),
      [
        "the corrected image line",
        "the exact image line",
        "the pull command for the corrected file",
        "the up command for the corrected file",
      ],
    ],
    [
      "stack",
      stack(),
      installed("swarm_stack", [
        ["backup", "backup"],
        ["edit_image", "image: x:0.6"],
        ["stack_deploy", "deploy x"],
        ["logs", "logs x"],
      ]),
      [
        "the corrected image line",
        "the exact image line",
        "the deploy command for the corrected file",
      ],
    ],
  ])("each %s name is once on the page", async (_kind, body, info, names) => {
    await renderInRouter(() => (
      <>
        <FileVersionSteps file={body} kind={body.kind as "compose" | "stack"} />
        <InstallSteps info={info} />
      </>
    ));
    const all = buttons();
    expect(all.length).toBeGreaterThan(names.length);
    expect(new Set(all).size).toBe(all.length);
    for (const name of names) expect(all).toContain(`Copy ${name}`);
  });
});
