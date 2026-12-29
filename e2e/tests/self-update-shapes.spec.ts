// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// What a one-click update shows of each install that can have one, in a real browser at the width of
// a phone (SELF-06, SELF-07; D-13, D-30, D-31, D-33): docker run, compose, a swarm stack and a swarm
// service. The browser is given every answer of self-update-answers.ts, with names of a node, a
// stack and a service, a path and an image reference of 255 characters, none of them with a place
// to break, so that what would push a page sideways is there. Nothing on the server is changed.
//
// Every screen is looked at with expectScreen, as in self-update.spec.ts.

import type { Page } from "@playwright/test";

import { AUTH_STATE } from "./env";
import { expect, PHONE, test } from "./helpers";
import {
  check,
  type FileAfter,
  isSwarm,
  LONG,
  notLocal,
  type Shape,
  UpdateServer,
} from "./self-update-answers";
import {
  button,
  expectFrame,
  open,
  picture,
  pressUpdate,
  type Seen,
  screens,
} from "./self-update-screens";

test.use({ storageState: AUTH_STATE, viewport: PHONE });
// Each test here loads pages many times over and checks a screen after each.
test.describe.configure({ timeout: 90_000 });

const install = (page: Page) => page.locator("#install");
const readinessSection = (page: Page) => page.locator("#update-readiness");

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
    command: "docker node update --availability active",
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
