// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// What a one-click update shows of each install that can have one, in a real browser at the width of
// a phone (SELF-06, SELF-07; D-13, D-30, D-31, D-33): docker run, compose, a swarm stack and a swarm
// service. The browser is given every answer of self-update-answers.ts, with names of a node, a
// stack and a service, a path and an image reference of 255 characters, none of them with a place
// to break, so that what would push a page sideways is there. Nothing on the server is changed.
//
// After those come what is new around the dialog: the file section of About in each of its states,
// the bell's entry about that file and where its link lands, Last update of a swarm service and the
// late words of the screen that waits, at 200 % zoom too.
//
// Every screen is looked at with expectScreen, as in self-update.spec.ts.

import type { Locator, Page } from "@playwright/test";

import { AUTH_STATE } from "./env";
import { expect, PHONE, test } from "./helpers";
import {
  check,
  type FileAfter,
  type FileKind,
  fileImage,
  fileWarning,
  installOf,
  isSwarm,
  LONG,
  notLocal,
  type Shape,
  SNAPSHOT,
  TASK_ERROR,
  UpdateServer,
} from "./self-update-answers";
import {
  bell,
  button,
  card,
  confirm,
  expectFrame,
  lastUpdate,
  later,
  lines,
  open,
  overlay,
  PROBE_EVERY_MS,
  picture,
  popover,
  pressUpdate,
  type Seen,
  screens,
  settle,
  ZOOMED,
} from "./self-update-screens";

test.use({ storageState: AUTH_STATE, viewport: PHONE });
// Each test here loads pages many times over and checks a screen after each.
test.describe.configure({ timeout: 90_000 });

const install = (page: Page) => page.locator("#install");
const readinessSection = (page: Page) => page.locator("#update-readiness");
const fileSection = (page: Page) => page.locator("#file-version");

// The top of a section a person was put on is this far from the top of the window, its scroll margin.
const ARRIVED_AT_PX = 16;

// A section a person arrived at by an address stands at the top of the window, with the focus on its
// heading, once everything above it has been read.
async function expectArrived(page: Page, section: Locator, name: string): Promise<void> {
  const heading = section.getByRole("heading", { level: 2, name, exact: true });
  await expect(heading).toBeFocused();
  await expect(page.getByRole("main").locator('[aria-busy="true"]')).toHaveCount(0);
  await settle(page);
  await expect(heading).toBeInViewport({ ratio: 0.99 });
  const top = await section.evaluate((el) => el.getBoundingClientRect().top);
  expect(Math.abs(top - ARRIVED_AT_PX), `${name} is ${top}px from the top`).toBeLessThanOrEqual(8);
}

// Where each of these stands, from the top of the page down.
async function expectOrder(parts: Locator[], what: string): Promise<void> {
  const tops: number[] = [];
  for (const part of parts) {
    tops.push(await part.evaluate((el) => el.getBoundingClientRect().top + window.scrollY));
  }
  expect(tops, `${what}: the order`).toEqual([...tops].sort((a, b) => a - b));
  expect(new Set(tops).size, `${what}: each on its own line`).toBe(tops.length);
}

// What the dialog's warning box says not to do meanwhile, and what the block above it says of the
// file, by shape.
const SHAPES: { shape: Shape; name: string; meanwhile: string; after: FileAfter[] }[] = [
  {
    shape: "docker_run",
    name: "a docker run",
    meanwhile:
      "Don't remove or prune containers on this host until the update is done. The old TierPlan container is the way back.",
    after: ["none"],
  },
  {
    shape: "compose",
    name: "a compose",
    meanwhile:
      "Don't run docker compose for this project until the update is done. docker compose up can delete the old TierPlan container, and then there's no way back. Don't remove or prune containers either.",
    after: ["older", "stays", "unknown", "none"],
  },
  {
    shape: "swarm_stack",
    name: "a swarm stack",
    meanwhile:
      "Until the update is done, don't deploy this stack, change TierPlan's service or prune this node. If something else changes the service, TierPlan stops the update and doesn't go back by itself.",
    after: ["older", "stays", "unknown", "none"],
  },
  {
    shape: "swarm_service",
    name: "a swarm service",
    meanwhile:
      "Until the update is done, don't change TierPlan's service or prune this node. If something else changes the service, TierPlan stops the update and doesn't go back by itself.",
    after: ["none"],
  },
];

// Words of the block that says what the file will name, for compose and for a stack.
const AFTERWARDS: Record<FileAfter, Partial<Record<Shape, string>>> = {
  older: {
    compose: "will then name an older TierPlan, and compose could start that again",
    swarm_stack: "will then name an older TierPlan, and your next stack deploy could start it",
  },
  stays: {
    compose: "The next docker compose up -d restarts TierPlan once more",
    swarm_stack: "The next docker stack deploy restarts TierPlan once",
  },
  unknown: {
    compose: "TierPlan can't tell which version your file named",
    swarm_stack: "TierPlan can't tell which version your file named",
  },
  none: {},
};

// The corrected paragraph, which every shape has (D-44).
const REFUSED_MEANWHILE = "No change is accepted meanwhile, so going back loses none.";

// Each way the swarm check can end that is not passed: what is wrong, and what the section says.
const SWARM_CHECKS: {
  name: string;
  state: string;
  reason: string;
  says: string;
  command: string;
}[] = [
  {
    name: "no leader",
    state: "failed",
    reason: "no_quorum",
    says: "The swarm has no leader, so no service can be changed.",
    command: "",
  },
  {
    name: "a node that is not ready",
    state: "failed",
    reason: "node_not_ready",
    says: `${LONG.node} isn't ready in the swarm.`,
    command: "docker node ls",
  },
  {
    name: "a node that is not active",
    state: "failed",
    reason: "node_not_active",
    says: `${LONG.node} is paused or drained.`,
    command: `docker node update --availability active ${LONG.node}`,
  },
  {
    name: "a service still being updated",
    state: "failed",
    reason: "update_running",
    says: "Swarm is still updating TierPlan's service.",
    command: `docker service ps ${LONG.service}`,
  },
  {
    name: "not checked",
    state: "unknown",
    reason: "engine_no_answer",
    says: "TierPlan couldn't check the swarm.",
    command: "",
  },
];

const swarmCheck = (reason: string, state = "failed") =>
  check("swarm", state, {
    reason,
    node: reason.startsWith("node_") ? LONG.node : "",
    service: reason === "update_running" ? LONG.service : "",
  });

for (const { shape, name, meanwhile, after } of SHAPES) {
  test(`${name} install: what it can do, the checks and the dialog fit a 375px screen`, async ({
    page,
    tracker,
  }) => {
    const server = new UpdateServer(LONG);
    await server.serve(page.context());
    await page.clock.install();
    // A dialog that asks before the page is left is answered, so that the next state can be opened.
    page.on("dialog", (dialog) => void dialog.accept());
    const { looked, expectScreen } = screens(server);
    const seen = (on: Seen["on"], buttons: Seen["buttons"] = [], code = false): Seen => ({
      page,
      tracker,
      on,
      buttons,
      code,
    });
    const swarm = isSwarm(shape);
    const readiness = readinessSection(page);
    const again = button(readiness, "Check again: update readiness");

    server.as(shape);
    await open(page, "/settings/about");
    await expect(install(page)).toContainText("This install supports one-click updates.");
    if (swarm) await expect(install(page)).toContainText(LONG.node);
    if (shape !== "docker_run") await expect(install(page)).toContainText(LONG.service);
    await expectScreen("what it can do", seen([install(page)]));
    await picture(page, `${shape}-capability`, install(page));

    await expect(readiness).toContainText(`Ready to update to ${LONG.to}.`);
    await expect(readiness.getByRole("listitem")).toHaveCount(swarm ? 6 : 5);
    await expect(
      readiness.getByRole("listitem").filter({ hasText: "The swarm can carry out an update now." }),
    ).toHaveCount(swarm ? 1 : 0);
    await expectScreen("every check passed", seen([readiness], [again]));

    if (swarm) {
      for (const each of SWARM_CHECKS) {
        server.readiness = server.ready([swarmCheck(each.reason, each.state)]);
        await open(page, "/settings/about");
        await expect(readiness).toContainText(
          each.state === "failed"
            ? "Not ready. 1 check failed."
            : "Not ready. 1 check couldn't be made.",
        );
        // The check that did not pass comes first.
        const first = readiness.getByRole("listitem").first();
        await expect(first).toContainText(each.says);
        if (each.command) await expect(first).toContainText(each.command);
        await expectScreen(`the swarm check, ${each.name}`, seen([readiness], [again]));
        await picture(page, `${shape}-check-${each.reason}`, readiness);
      }

      server.as(shape);
      server.install = notLocal(LONG, shape);
      server.state = { button: "hidden", inProgress: null, last: null, download: null };
      server.readiness = server.ready([], { capability: "no" });
      await open(page, "/settings/about");
      await expect(install(page)).toContainText("This install doesn't support one-click updates.");
      await expect(install(page)).toContainText(
        `The data directory ${LONG.dir} is on a network volume, such as NFS`,
      );
      await expect(install(page)).toContainText(
        "You can still update it by hand, with the steps below.",
      );
      await expect(button(page, `Update to ${LONG.to}`)).toHaveCount(0);
      await expectScreen("data that is not on the node", seen([install(page)], [], true));
      await picture(page, `${shape}-data-not-local`, install(page));
    }

    const keep = `Keep ${LONG.from}`;
    for (const each of after) {
      const what = `the dialog, file ${each}`;
      server.as(shape, each);
      await open(page, "/settings/about");
      const dialog = await pressUpdate(page, LONG.to);
      await expect(dialog.getByText("All checks passed.")).toBeVisible();
      await expect(dialog).toContainText(REFUSED_MEANWHILE);
      await expect(dialog).toContainText(meanwhile);
      const words = AFTERWARDS[each][shape];
      const heading = dialog.getByRole("heading", {
        name: /^Afterwards: your (compose|stack) file$/,
      });
      await expect(heading, what).toHaveCount(words ? 1 : 0);
      if (words) await expect(dialog, what).toContainText(words);
      await expectFrame(dialog, what);
      await expectScreen(
        what,
        seen([dialog], [button(dialog, keep), button(dialog, "Update now")]),
      );
      await picture(page, `${shape}-dialog-${each}`);
      // The box and what stands above it, which the middle of the dialog scrolls to.
      await dialog.getByText(meanwhile).scrollIntoViewIfNeeded();
      await picture(page, `${shape}-dialog-${each}-box`);
    }

    if (swarm) {
      // A swarm check that fails blocks in the dialog too, under a reason in swarm's words.
      server.as(shape);
      const answer = server.ready([swarmCheck("node_not_ready")]);
      if (answer.target) {
        answer.target.rolledBack = { at: "2026-12-20T09:00:00Z", reason: "start_failed" };
      }
      server.readiness = answer;
      await open(page, "/settings/about");
      const dialog = await pressUpdate(page, LONG.to);
      await expect(dialog).toContainText(`${LONG.node} isn't ready in the swarm.`);
      await expect(dialog).toContainText("Swarm couldn't start a task with the new version.");
      await expectFrame(dialog, "the dialog, a swarm check failed");
      await expectScreen(
        "the dialog, a swarm check failed",
        seen([dialog], [button(dialog, "Close")]),
      );
    }

    // Without a file there is no section about one.
    if (shape === "docker_run" || shape === "swarm_service") {
      await expect(page.locator("#file-version")).toHaveCount(0);
    }

    const dialogs = after.map((each) => `the dialog, file ${each}`);
    expect(looked).toEqual([
      "what it can do",
      "every check passed",
      ...(swarm
        ? [
            ...SWARM_CHECKS.map((each) => `the swarm check, ${each.name}`),
            "data that is not on the node",
          ]
        : []),
      ...dialogs,
      ...(swarm ? ["the dialog, a swarm check failed"] : []),
    ]);
  });
}

type State = Parameters<typeof fileImage>[2];
type File = ReturnType<typeof fileImage>;

interface Filed {
  name: string;
  file: File;
  says: string[];
  // The names of the copy buttons of a section that says how to correct the file, in their order.
  // Without any, the section is one quiet sentence.
  copies: string[];
}

// Every state of the file section, of one kind of file.
function filed(kind: FileKind): Filed[] {
  const noun = `${kind} file`;
  const proposed = "Copy the corrected image line";
  const exact = "Copy the exact image line";
  const commands =
    kind === "compose"
      ? [
          "Copy the pull command for the corrected file",
          "Copy the up command for the corrected file",
        ]
      : ["Copy the deploy command for the corrected file"];
  const all = [proposed, exact, ...commands];
  const of = (state: State, more: Partial<File> = {}) => fileImage(LONG, kind, state, more);
  const quiet = (name: string, file: File, ...says: string[]): Filed => ({
    name,
    file,
    says,
    copies: [],
  });
  const older = `When it was last applied, your ${noun} named TierPlan v0.4.`;
  const unbounded = `image: ${LONG.repository}:${LONG.from.slice(1)}`;

  const states: Filed[] = [
    quiet("matches", of("matches"), "That matches the TierPlan that's running."),
    quiet("newer", of("newer"), "which is newer than the TierPlan that's running."),
    { name: "older", file: of("older"), says: [older, "Running now"], copies: all },
    {
      name: "older, without commands",
      file: of("older", { steps: [] }),
      says: [older, "TierPlan can't write the commands for this install."],
      copies: [proposed, exact],
    },
    {
      name: "older, without an exact line",
      file: of("older", { exactLine: unbounded }),
      says: [older],
      copies: [proposed, ...commands],
    },
    {
      name: "another image",
      file: of("other_image"),
      says: [`your ${noun} named another image than the one TierPlan runs.`],
      copies: all,
    },
    quiet("unknown", of("unknown"), "TierPlan can't tell how that compares"),
    quiet(
      "unknown, without an image",
      of("unknown", { image: "" }),
      `TierPlan can't tell which version your ${noun} named.`,
    ),
    quiet("not read", of("unreadable"), `TierPlan couldn't read which image your ${noun}`),
  ];
  if (kind === "compose") {
    // Without the files of the project the command has a part that the person has to fill in.
    // biome-ignore lint/suspicious/noTemplateCurlyInString: a shell's expansion, as the server writes it
    const guard = '"${COMPLETE_THIS_COMMAND:?add the --env-file options you use}"';
    const command = (verb: string) =>
      `docker compose -p ${LONG.stack} ${guard} ${verb} ${LONG.service}`;
    states.push({
      name: "older, without a path",
      file: of("older", {
        paths: [],
        steps: [
          { kind: "compose_pull", command: command("pull") },
          { kind: "compose_up", command: command("up -d --no-deps") },
        ],
      }),
      says: [older, "TierPlan can't name the file this was started from."],
      copies: all,
    });
  } else {
    states.push(
      quiet(
        "on a worker",
        of("unreadable", { reason: "worker" }),
        "TierPlan runs on a swarm worker",
      ),
    );
  }
  return states;
}

const FILES: { kind: FileKind; shape: Shape; heading: string }[] = [
  { kind: "compose", shape: "compose", heading: "Your compose file" },
  { kind: "stack", shape: "swarm_stack", heading: "Your stack file" },
];

const GUIDE_LINK = /^When your file names an older version/;

for (const { kind, shape, heading } of FILES) {
  test(`the ${kind} file section in each state fits a 375px screen`, async ({ page, tracker }) => {
    const server = new UpdateServer(LONG);
    await server.serve(page.context());
    const { looked, expectScreen } = screens(server);
    const section = fileSection(page);
    const states = filed(kind);

    for (const each of states) {
      server.as(shape);
      server.install = { ...installOf(LONG, shape), fileImage: each.file };
      await open(page, "/settings/about#file-version");
      for (const words of each.says) await expect(section, each.name).toContainText(words);
      await expectArrived(page, section, heading);

      const full = each.copies.length > 0;
      await expect(section.locator("pre"), each.name).toHaveCount(each.copies.length);
      await expect(
        section.getByRole("heading", { name: "Change the file, then apply it" }),
        each.name,
      ).toHaveCount(full ? 1 : 0);
      const buttons = each.copies.map((label) => button(section, label));
      if (full) buttons.push(section.getByRole("link", { name: GUIDE_LINK }));
      await expectScreen(each.name, {
        page,
        tracker,
        on: [section],
        buttons,
        code: full,
      });
      await picture(page, `${kind}-file-${each.name.replaceAll(/[, ]+/g, "-")}`, section);
    }

    expect(looked).toEqual(states.map((each) => each.name));
  });
}

test("the bell's entry about the file fits, and its link lands on the section", async ({
  page,
  tracker,
}) => {
  const server = new UpdateServer(LONG);
  await server.serve(page.context());
  const { looked, expectScreen } = screens(server);
  const forms: {
    kind: FileKind;
    shape: Shape;
    state: "older" | "other_image";
    ending: "updated" | "rolledBack";
    title: string;
    // Where the person is when the bell is opened.
    from: string;
  }[] = [
    {
      kind: "compose",
      shape: "compose",
      state: "older",
      ending: "updated",
      title: "Your compose file named TierPlan v0.4",
      from: "/settings/access/teams",
    },
    {
      kind: "compose",
      shape: "compose",
      state: "other_image",
      ending: "rolledBack",
      title: "Your compose file named another image",
      from: "/environments",
    },
    {
      kind: "stack",
      shape: "swarm_stack",
      state: "older",
      ending: "rolledBack",
      title: "Your stack file named TierPlan v0.4",
      from: "/settings/about",
    },
    {
      kind: "stack",
      shape: "swarm_stack",
      state: "other_image",
      ending: "updated",
      title: "Your stack file named another image",
      from: "/settings/access/teams",
    },
  ];

  for (const { kind, shape, state, ending, title, from } of forms) {
    const name = `${kind}, ${state}`;
    server.as(shape);
    server.end(ending);
    server.install = {
      ...installOf(LONG, shape),
      fileImage: fileImage(LONG, kind, state, { running: server.version }),
    };
    server.warnings.push(fileWarning(kind, state));

    await open(page, from);
    await bell(page).click();
    const entry = popover(page).locator('[data-warning="file_outdated"]');
    await expect(entry, name).toContainText(title);
    // The file's entry is the last of the warnings: after an outcome that is one, before the notice
    // of a good update. It cannot be dismissed.
    await expect
      .poll(() =>
        popover(page)
          .locator("[data-warning]")
          .evaluateAll((all) => all.map((el) => el.getAttribute("data-warning"))),
      )
      .toEqual(
        ending === "updated"
          ? ["file_outdated", "update_outcome"]
          : ["update_outcome", "file_outdated"],
      );
    await expect(entry.getByRole("button")).toHaveCount(0);
    const link = entry.getByRole("link", { name: "View in About" });
    await expectScreen(`the bell, ${name}`, {
      page,
      tracker,
      on: [popover(page)],
      buttons: [link],
    });
    await picture(page, `bell-${kind}-${state}`);

    await link.click();
    await expect(page, name).toHaveURL(/\/settings\/about#file-version$/);
    await expect(popover(page)).toHaveCount(0);
    await expectArrived(page, fileSection(page), `Your ${kind} file`);
    await expectScreen(`where the link lands, ${name}`, {
      page,
      tracker,
      on: [fileSection(page)],
      code: true,
    });
    await picture(page, `bell-${kind}-${state}-arrived`);
  }

  expect(looked).toEqual(
    forms.flatMap(({ kind, state }) => [
      `the bell, ${kind}, ${state}`,
      `where the link lands, ${kind}, ${state}`,
    ]),
  );
});

// What the log of a new version that started and failed can hold.
const LINES = [
  `2026-12-27T09:01:00Z level=ERROR msg="migration failed"`,
  `2026-12-27T09:01:01Z level=ERROR ${"x".repeat(1000)}`,
  "",
].join("\n");

const SETTINGS_KEPT = "TierPlan couldn't put your service's update settings back.";

for (const { shape, name, form } of [
  {
    shape: "swarm_stack",
    name: "a stack",
    form: "with docker service update or your next stack deploy (check its image line first).",
  },
  {
    shape: "swarm_service",
    name: "a service made by hand",
    form: "Set your settings again on a manager, with docker service update.",
  },
] as const) {
  test(`Last update of ${name} fits a 375px screen, with swarm's error`, async ({
    page,
    tracker,
  }) => {
    const server = new UpdateServer(LONG);
    await server.serve(page.context());
    const { looked, expectScreen } = screens(server);
    const section = lastUpdate(page);
    const show = button(section, "Show the log");
    const log = section.getByRole("region", { name: `Log of ${LONG.to}`, exact: true });
    const reason = section.getByText("Swarm couldn't start a task with the new version.");
    const snapshot = section.getByText("The copy of the database from before the update is");
    const box = section.getByText(SETTINGS_KEPT);
    const error = log.getByText(TASK_ERROR, { exact: true });
    const seen = (buttons: Locator[]): Seen => ({ page, tracker, on: [section], buttons });
    const openLog = () => [button(section, "Hide the log"), button(section, "Copy log")];
    async function closedThenOpen(what: string, lines: () => Promise<void>): Promise<void> {
      await expectScreen(what, seen([show]));
      await picture(page, `${shape}-last-update-${what.replaceAll(" ", "-")}`, section);
      await show.click();
      await expect(log.getByText("Swarm's error", { exact: true })).toBeVisible();
      await expect(error).toBeVisible();
      await lines();
      await expectScreen(`${what}, the log open`, seen(openLog()));
      await picture(page, `${shape}-last-update-${what.replaceAll(" ", "-")}-log`, section);
    }

    // A new version whose task never ran: swarm's error alone, and what is left to do.
    server.as(shape);
    server.end("failed", {
      reason: "start_failed",
      exitCode: null,
      snapshot: SNAPSHOT,
      settingsNotRestored: true,
    });
    server.log = { text: "", taskError: TASK_ERROR, truncated: false };
    await open(page, "/settings/about#last-update");
    await expect(section).toContainText(`backups/${SNAPSHOT}`);
    await expect(section).toContainText(form);
    await expectOrder(
      [
        section.getByText(`The update to ${LONG.to} failed.`),
        section.locator("dl"),
        reason,
        section.getByText("TierPlan can't say that everything is as it was."),
        snapshot,
        box,
        section.getByRole("link", { name: "What to do if an update doesn't finish" }),
        section.getByRole("heading", { name: "Log of the version that failed" }),
      ],
      "failed",
    );
    await closedThenOpen("failed", async () => {
      await expect(log).toContainText("No log lines were kept.");
    });

    // One that ran and failed: the error stands above its lines. Nothing names a snapshot.
    server.as(shape);
    server.end("rolledBack", { reason: "start_failed", settingsNotRestored: true });
    server.log = { text: LINES, taskError: TASK_ERROR, truncated: true };
    await open(page, "/settings/about#last-update");
    await expect(reason).toBeVisible();
    await expect(box).toBeVisible();
    await expect(snapshot).toHaveCount(0);
    await closedThenOpen("rolled back", async () => {
      await expectOrder([error, log.getByText('msg="migration failed"')], "the log");
      await expect(log).not.toContainText("No log lines were kept.");
    });

    // The box comes after a good update too.
    server.as(shape);
    server.end("updated", { settingsNotRestored: true });
    await open(page, "/settings/about#last-update");
    await expect(section).toContainText(`TierPlan was updated to ${LONG.to}.`);
    await expect(box).toBeVisible();
    await expect(section).toContainText(form);
    await expectScreen("updated", seen([]));
    await picture(page, `${shape}-last-update-updated`, section);

    expect(looked).toEqual([
      "failed",
      "failed, the log open",
      "rolled back",
      "rolled back, the log open",
      "updated",
    ]);
  });
}

// What the screen says when an update takes too long, by how TierPlan was installed.
const LATE =
  "This is longer than an update should take. Check the host where TierPlan runs, using the upgrade guide.";
const LATE_BODIES: Record<Shape, string> = {
  docker_run: `${LATE} Don't remove any containers first. This page keeps checking.`,
  compose: `${LATE} Don't remove any containers or run docker compose for this project first. This page keeps checking.`,
  swarm_stack: `${LATE} Don't remove any containers, deploy the stack or change TierPlan's service first. This page keeps checking.`,
  swarm_service: `${LATE} Don't remove any containers or change TierPlan's service first. This page keeps checking.`,
};

test("the late words of each shape fit the waiting screen, at 200 % zoom too", async ({
  page,
  tracker,
}) => {
  const server = new UpdateServer(LONG);
  await server.serve(page.context());
  await page.clock.install();
  page.on("dialog", (dialog) => void dialog.accept());
  const { looked, expectScreen } = screens(server);
  const tick = () => page.clock.runFor(PROBE_EVERY_MS);
  async function bothZooms(name: string): Promise<void> {
    const on = [overlay(page)];
    await expectScreen(name, { page, tracker, on });
    await page.setViewportSize(ZOOMED);
    await expectScreen(`${name}, 200 % zoom`, { page, tracker, on, covering: true });
    await page.setViewportSize(PHONE);
  }

  for (const { shape } of SHAPES) {
    server.as(shape);
    await open(page, "/settings/about");
    await confirm(await pressUpdate(page, LONG.to));
    await expect(card(page)).toBeVisible();

    server.away = true;
    await later(page, 10 * 60_000);
    await tick();
    await expect(card(page).getByRole("heading")).toHaveText("TierPlan hasn't come back");
    await expect(lines(page).getByText(LATE_BODIES[shape], { exact: true })).toBeVisible();
    await bothZooms(`${shape}, late, no answer`);
    await picture(page, `${shape}-late-no-answer`);

    server.hold();
    await tick();
    await expect(card(page).getByRole("heading")).toHaveText("The update is taking too long");
    await expect(lines(page).getByText(LATE_BODIES[shape], { exact: true })).toBeVisible();
    await bothZooms(`${shape}, late, answering`);
  }

  expect(looked).toEqual(
    SHAPES.flatMap(({ shape }) =>
      [`${shape}, late, no answer`, `${shape}, late, answering`].flatMap((name) => [
        name,
        `${name}, 200 % zoom`,
      ]),
    ),
  );
});
