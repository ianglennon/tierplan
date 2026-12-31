// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// "How TierPlan was installed" and "Update readiness" on Settings > About, at the width of a phone
// (SELF-01, SELF-02). The browser is given long answers of the two routes and of the release check:
// long commands, long paths and every check failed. The last test asks the test server itself,
// whose engine is not the one it runs in. Nothing on the server is changed.
//
// The fixture behind `test` also fails the spec on any Content-Security-Policy violation or
// request to another origin.

import { readFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";

import type { Locator, Page } from "@playwright/test";

import { AUTH_STATE, at } from "./env";
import {
  expect,
  expectNoSidewaysScroll,
  expectTouchTarget,
  expectWhole,
  PHONE,
  sidewaysScrollers,
  test,
} from "./helpers";

test.use({ storageState: AUTH_STATE, viewport: PHONE });

const ROOT = resolve(dirname(fileURLToPath(import.meta.url)), "../..");

const VERSION = "v0.4.0";
const DIGEST = `sha256:${"0123456789abcdef".repeat(4)}`;
const IMAGE = `ghcr.io/ianglennon/tierplan:${VERSION}@${DIGEST}`;
// A folder of 200 characters without a place to break it.
const LONG_PATH = `/srv/${"backups".repeat(27)}tierpl`;
const NODE = "node-with-a-very-long-host-name-in-the-second-rack.example.internal";
const names = (prefix: string, n: number) =>
  Array.from({ length: n }, (_, i) => `${prefix}_${String(i + 1).padStart(2, "0")}`);

const RELEASES = {
  enabled: true,
  storedEnabled: true,
  locked: false,
  lockVar: "",
  running: "v0.3.0",
  unavailableReason: "",
  offer: null,
  skip: null,
  blocked: null,
  lastCheckAt: "2026-12-24T09:30:00Z",
  lastOkAt: "2026-12-24T09:30:00Z",
  lastErrorCode: "",
  checking: false,
};

const step = (
  kind: string,
  command: string,
  more: { network?: string; files?: string[] } = {},
) => ({
  kind,
  command,
  network: more.network ?? "",
  files: more.files ?? [],
});
const reason = (code: string, more: { node?: string; dir?: string; path?: string } = {}) => ({
  code,
  node: more.node ?? "",
  dir: more.dir ?? "",
  path: more.path ?? "",
});
const manual = (block: string, steps: ReturnType<typeof step>[], service = "") => ({
  version: VERSION,
  skipped: false,
  block,
  steps,
  oldName: "tierplan-old",
  restartPolicy: "unless-stopped",
  scaleDown: service && `docker service scale ${service}=0`,
  scaleUp: service && `docker service scale ${service}=1`,
  missingEnv: [] as string[],
  missingOptions: [] as string[],
  dataDir: "/data",
  fileService: "tierplan",
});

// The answer of the install route, with the fields that no case needs left empty.
const install = (more: Record<string, unknown>) => ({
  shape: "docker_run",
  reason: "",
  socketPath: "/var/run/docker.sock",
  stack: "",
  project: "",
  service: "",
  container: "tierplan",
  node: null as null | { name: string; role: string },
  projectDir: "",
  image: IMAGE,
  capability: { verdict: "yes", reasons: [] as ReturnType<typeof reason>[], partial: false },
  manual: null as null | ReturnType<typeof manual>,
  noCommand: "",
  fileImage: null,
  ...more,
});

// A docker run command of 20 lines.
const RUN_COMMAND = [
  "docker run -d",
  "--name tierplan",
  "--restart unless-stopped",
  "-p 8080:7480",
  "-v /var/run/docker.sock:/var/run/docker.sock",
  `-v ${LONG_PATH}:/data`,
  ...names("EXTRA_SETTING", 13).map((n) => `-e ${n}=`),
  IMAGE,
].join(" \\\n  ");

const BACKUP = "docker exec -i tierplan tierplan backup --out - > tierplan-backup.tierplan";

const DOCKER_RUN = install({
  manual: {
    ...manual("update", [
      step("backup", BACKUP),
      step("pull", `docker pull ${IMAGE}`),
      step("stop", "docker stop tierplan"),
      step("restart_off", "docker update --restart=no tierplan"),
      step("rename", "docker rename tierplan tierplan-old"),
      step("run", RUN_COMMAND),
      step("connect", "docker network connect a-network-of-the-person tierplan", {
        network: "a-network-of-the-person-with-a-name-that-is-long-enough-to-wrap",
      }),
      step("logs", "docker logs tierplan"),
    ]),
    missingEnv: names("TIERPLAN_A_LONG_ENVIRONMENT_VARIABLE_NAME", 10),
    missingOptions: names("--an-option-that-the-command-does-not-write", 12),
  },
});

const COMPOSE_FILE_PATH = `/home/someone/a folder with spaces/${LONG_PATH.slice(1)}/compose.yaml`;
const COMPOSE = install({
  shape: "compose",
  project: "tierplan",
  service: "tierplan",
  container: "tierplan-tierplan-1",
  projectDir: LONG_PATH,
  capability: {
    verdict: "no",
    reasons: [reason("data_anonymous", { dir: LONG_PATH })],
    partial: true,
  },
  manual: manual("update", [
    step("backup", BACKUP),
    step("edit_image", `image: ${IMAGE}`, { files: [COMPOSE_FILE_PATH] }),
    step("compose_pull", `docker compose -p tierplan -f '${COMPOSE_FILE_PATH}' pull tierplan`),
    step(
      "compose_up",
      `docker compose -p tierplan -f '${COMPOSE_FILE_PATH}' up -d --no-deps tierplan`,
    ),
    step("logs", `docker compose -p tierplan -f '${COMPOSE_FILE_PATH}' logs tierplan`),
  ]),
});

// Reasons that leave the steps of an update: a new task has the data, if it starts on the right node.
const swarmCapability = {
  verdict: "no",
  reasons: [reason("swarm_replicas"), reason("swarm_not_pinned", { node: NODE })],
  partial: false,
};
const STACK = install({
  shape: "swarm_stack",
  stack: "a-stack-with-a-long-name-for-the-manager-of-the-whole-rack",
  service: "a-stack-with-a-long-name-for-the-manager-of-the-whole-rack_tierplan",
  container: "a-stack-with-a-long-name_tierplan.1.0123456789abcdefghijklmno",
  node: { name: NODE, role: "manager" },
  capability: swarmCapability,
  manual: manual(
    "update",
    [
      step("backup", BACKUP),
      step("edit_image", `image: ${IMAGE}`),
      step("stack_deploy", "docker stack deploy -c STACK_FILE a-stack-with-a-long-name-for-the"),
      step("logs", "docker service logs a-stack-with-a-long-name_tierplan"),
    ],
    "a-stack-with-a-long-name-for-the-manager-of-the-whole-rack_tierplan",
  ),
});

const SERVICE = install({
  shape: "swarm_service",
  service: "a-service-made-by-hand-with-a-name-of-some-length",
  container: "a-service-made-by-hand.1.0123456789abcdefghijklmno",
  node: { name: NODE, role: "worker" },
  capability: {
    verdict: "no",
    reasons: [reason("swarm_worker", { node: NODE })],
    partial: true,
  },
  manual: manual(
    "update",
    [
      step("backup", BACKUP),
      step(
        "service_update",
        `docker service update --update-order stop-first --image ${IMAGE} svc`,
      ),
      step("logs", "docker service logs a-service-made-by-hand-with-a-name-of-some-length"),
    ],
    "a-service-made-by-hand-with-a-name-of-some-length",
  ),
});

const DATA_LOSS = install({
  capability: {
    verdict: "no",
    reasons: [reason("auto_remove", { dir: LONG_PATH }), reason("data_tmpfs", { dir: LONG_PATH })],
    partial: false,
  },
  manual: {
    ...manual("fresh_install", [
      step("backup", BACKUP),
      step("new_install", IMAGE),
      step("restore", ""),
    ]),
    dataDir: LONG_PATH,
  },
});

const check = (id: string, state: string, more: Record<string, unknown> = {}) => ({
  id,
  state,
  reason: "",
  free: 0,
  needed: 0,
  dir: "",
  path: "",
  node: "",
  service: "",
  command: "",
  busy: [] as { kind: string; count: number }[],
  ...more,
});
const readiness = (checks: ReturnType<typeof check>[]) => ({
  capability: "yes",
  target: { version: VERSION, skipped: false, image: IMAGE, rolledBack: null },
  noTarget: "",
  checks,
  confirmation: "confirm-1",
  shape: "docker_run",
  fileAfter: { state: "none", tag: "" },
});

const PULL = `docker pull ${IMAGE}`;
const NOT_PULLED = check("pulled", "failed", { reason: "not_pulled", node: NODE, command: PULL });
const FAILED = readiness([
  check("socket", "failed", { reason: "socket_missing", path: LONG_PATH }),
  check("space", "failed", {
    reason: "not_enough_space",
    free: 1_048_576,
    needed: 3_221_225_472,
    dir: LONG_PATH,
  }),
  check("idle", "failed", {
    reason: "busy",
    busy: [
      { kind: "job", count: 12 },
      { kind: "operation_lock", count: 3 },
      { kind: "restore", count: 1 },
      { kind: "backup", count: 1 },
      { kind: "acme_order", count: 2 },
      { kind: "agent_update", count: 40 },
    ],
  }),
  check("verified", "failed", { reason: "not_verified" }),
  NOT_PULLED,
]);
const IDS = ["socket", "space", "idle", "verified", "pulled"];
const PASSED = readiness(IDS.map((id) => check(id, "passed")));
const only = (...failed: ReturnType<typeof check>[]) =>
  readiness(IDS.map((id) => failed.find((c) => c.id === id) ?? check(id, "passed")));

interface Answers {
  install: () => object;
  readiness: () => object;
}

// answer gives the page its three reads. Any other method than GET goes to the server, which the
// tests that press something count.
async function answer(page: Page, answers: Partial<Answers>): Promise<void> {
  await page.route("**/api/settings/releases", (route) => route.fulfill({ json: RELEASES }));
  await page.route("**/api/settings/install", (route) =>
    route.fulfill({ json: (answers.install ?? (() => DOCKER_RUN))() }),
  );
  await page.route("**/api/settings/update-readiness", (route) =>
    route.fulfill({ json: (answers.readiness ?? (() => PASSED))() }),
  );
}

const installSection = (page: Page) => page.locator("#install");
const readinessSection = (page: Page) => page.locator("#update-readiness");

// expectSentencesWhole asserts that every line of words of a section is on the screen from side to
// side and hides none of itself.
async function expectSentencesWhole(section: Locator, what: string): Promise<void> {
  const all = section.locator("p:visible, li:visible, dt, dd, h2, h3, h4");
  const count = await all.count();
  expect(count, `${what}: the section has words`).toBeGreaterThan(0);
  for (let i = 0; i < count; i++) {
    await expectWhole(all.nth(i), `${what}: line ${i + 1}`);
  }
}

// expectCodeBlocks asserts that nothing in a section scrolls sideways but its code blocks, that the
// end of the longest line of each can be reached inside its block, and that no block scrolls up and
// down.
async function expectCodeBlocks(section: Locator, what: string): Promise<void> {
  const scrollers = await sidewaysScrollers(section);
  expect(scrollers.length, `${what}: a command is wider than the screen`).toBeGreaterThan(0);
  expect(
    scrollers.filter((name) => !name.startsWith("PRE ")),
    `${what}: only code blocks scroll sideways`,
  ).toEqual([]);

  const blocks = await section.locator("pre").evaluateAll((all) =>
    all.map((pre) => {
      pre.scrollLeft = pre.scrollWidth;
      const code = pre.querySelector("code");
      const box = pre.getBoundingClientRect();
      return {
        room: pre.scrollWidth - pre.clientWidth,
        scrolled: pre.scrollLeft,
        // How far the text still sticks out at the right after scrolling to the end.
        beyond: (code?.getBoundingClientRect().right ?? Number.POSITIVE_INFINITY) - box.right,
        down: pre.scrollHeight - pre.clientHeight,
        right: box.right,
      };
    }),
  );
  for (const [i, b] of blocks.entries()) {
    const block = `${what}: code block ${i + 1}`;
    expect(b.right, `${block} ends inside the screen`).toBeLessThanOrEqual(PHONE.width);
    expect(b.beyond, `${block}: the end of its longest line is reached`).toBeLessThanOrEqual(1);
    expect(b.scrolled, `${block} scrolls to its end`).toBeGreaterThanOrEqual(b.room - 1);
    expect(b.down, `${block} has no scroll of its own up and down`).toBeLessThanOrEqual(1);
  }
}

// expectCopyButtons asserts that a section has one copy button for each command, each whole, 44 px
// high and with a name that no other button of the page has.
async function expectCopyButtons(page: Page, section: Locator, count: number): Promise<void> {
  const buttons = section.getByRole("button", { name: /^Copy / });
  await expect(buttons).toHaveCount(count);
  const nameOf = (el: Element) => el.getAttribute("aria-label") ?? "";
  const everywhere = await page
    .getByRole("main")
    .getByRole("button", { name: /^Copy / })
    .evaluateAll((all) => all.map((el) => el.getAttribute("aria-label") ?? ""));
  for (let i = 0; i < count; i++) {
    const button = buttons.nth(i);
    const name = await button.evaluate(nameOf);
    expect(
      everywhere.filter((n) => n === name),
      `buttons named "${name}"`,
    ).toHaveLength(1);
    await expectTouchTarget(button, name);
  }
}

// The lines of the box above the steps of a swarm service that the update could move (CR-C1).
const PIN = "Without one, swarm can start the new TierPlan on another node, with an empty volume.";
const SWARM_LINES = [
  {
    what: "a stack that isn't pinned",
    body: STACK,
    lines: [
      "Before you run step 3, make it a replicated service with 1 replica. TierPlan's database allows one writer.",
      `Before you run step 3, add a placement constraint that keeps the service on ${NODE}, unless its volume is one that every node can reach. ${PIN}`,
    ],
  },
  {
    what: "a service seen from a worker",
    body: SERVICE,
    lines: [
      `Before you run step 2, check that a placement constraint keeps the service on ${NODE}, unless its volume is one that every node can reach. ${PIN}`,
    ],
  },
];

for (const { what, body, lines } of SWARM_LINES) {
  test(`${what} is warned about on a 375px screen, before the steps`, async ({ page }) => {
    await answer(page, { install: () => body });
    await page.goto(at("/settings/about"));
    const section = installSection(page);
    const steps = section.getByRole("heading", { name: `Update by hand to ${VERSION}` });
    await expect(steps).toBeVisible();
    const first = await section.locator("pre").first().boundingBox();
    for (const line of lines) {
      const said = section.getByText(line, { exact: true });
      await expectWhole(said, `${what}: the warning`);
      expect((await said.boundingBox())?.y, `${what}: above the first command`).toBeLessThan(
        first?.y ?? 0,
      );
    }
    await expectNoSidewaysScroll(page, what);
  });
}

// The install section with one answer: it fits, and everything in it can be reached.
async function expectInstallFits(
  page: Page,
  body: ReturnType<typeof install>,
  what: string,
): Promise<void> {
  await answer(page, { install: () => body });
  await page.goto(at("/settings/about"));
  const section = installSection(page);
  const version = body.manual?.version ?? "";
  await expect(
    section.getByRole("heading", { name: `Update by hand to ${version}` }),
  ).toBeVisible();
  await expectNoSidewaysScroll(page, what);
  await expectSentencesWhole(section, what);
  await expectCodeBlocks(section, what);
  const commands = body.manual?.steps.filter((s) => s.command !== "").length ?? 0;
  await expectCopyButtons(page, section, commands);
  await expectNoSidewaysScroll(page, `${what}, after scrolling`);
}

test("the mocked answers have the fields of the API", () => {
  interface Schema {
    $ref?: string;
    oneOf?: Schema[];
    type?: string;
    items?: Schema;
    properties?: Record<string, Schema>;
    description?: string;
  }
  const api = JSON.parse(readFileSync(resolve(ROOT, "openapi.json"), "utf8")) as {
    components: { schemas: Record<string, Schema> };
  };
  const schemaOf = (ref: string): Schema =>
    api.components.schemas[ref.replace("#/components/schemas/", "")] ?? {};

  // The fields that hold one of a list of words, which the schema's description names. The API has
  // no enum for them.
  const CODED = new Set([
    "block",
    "code",
    "id",
    "kind",
    "noCommand",
    "noTarget",
    "reason",
    "role",
    "shape",
    "state",
    "verdict",
  ]);

  // compare notes every object whose keys are not those of its schema, at any depth, and every
  // word of a coded field that its schema does not name.
  const wrong: string[] = [];
  const compare = (value: unknown, schema: Schema, path: string): void => {
    if (schema.$ref) {
      compare(value, schemaOf(schema.$ref), path);
      return;
    }
    if (schema.oneOf) {
      const other = schema.oneOf.find((s) => s.type !== "null");
      if (value !== null && other) compare(value, other, path);
      return;
    }
    if (Array.isArray(value)) {
      for (const [i, item] of value.entries()) compare(item, schema.items ?? {}, `${path}[${i}]`);
      return;
    }
    if (typeof value !== "object" || value === null) {
      if (schema.properties) wrong.push(`${path}: not an object`);
      return;
    }
    const fields = Object.keys(schema.properties ?? {})
      .filter((key) => key !== "$schema")
      .sort();
    const keys = Object.keys(value).sort();
    if (keys.join() !== fields.join()) wrong.push(`${path}: ${keys} is not ${fields}`);
    for (const [key, item] of Object.entries(value)) {
      const field = schema.properties?.[key] ?? {};
      if (CODED.has(key) && typeof item === "string" && item !== "") {
        if (!new RegExp(`\\b${item}\\b`).test(field.description ?? "")) {
          wrong.push(`${path}.${key}: the API does not name "${item}"`);
        }
      }
      compare(item, field, `${path}.${key}`);
    }
  };

  const bodies: [string, object][] = [
    ["SelfInstallBody", DOCKER_RUN],
    ["SelfInstallBody", COMPOSE],
    ["SelfInstallBody", STACK],
    ["SelfInstallBody", SERVICE],
    ["SelfInstallBody", DATA_LOSS],
    ["ReadinessBody", FAILED],
    ["ReadinessBody", PASSED],
    ["ReadinessBody", only(NOT_PULLED)],
    ["ReleaseStateBody", RELEASES],
  ];
  for (const [name, body] of bodies) {
    compare(body, schemaOf(name), name);
  }
  expect(wrong).toEqual([]);
});

// The block of the manual follows from the reasons, as the server chooses it (D-37): a new install
// where a new container would not have the data, and where the container was started with --rm.
test("the mocked answers are ones the server gives", () => {
  for (const body of [DOCKER_RUN, COMPOSE, STACK, SERVICE, DATA_LOSS]) {
    const swarm = body.shape.startsWith("swarm_");
    const fresh = body.capability.reasons.some(({ code }) =>
      code === "data_anonymous"
        ? swarm
        : ["auto_remove", "data_not_mounted", "data_tmpfs"].includes(code),
    );
    expect(body.manual?.block, `${body.shape}: the block`).toBe(fresh ? "fresh_install" : "update");
  }
  const written = readFileSync(resolve(ROOT, "internal/selfupdate/command.go"), "utf8");
  expect(written, "the backup command is the server's").toContain(
    BACKUP.replace("docker exec -i tierplan ", ""),
  );
});

test("a docker run install with a long command fits a 375px screen", async ({ page }) => {
  expect(RUN_COMMAND.split("\n")).toHaveLength(20);
  expect(LONG_PATH).toHaveLength(200);
  await expectInstallFits(page, DOCKER_RUN, "docker run");

  const section = installSection(page);
  for (const label of ["Environment variables (values are never shown)", "Other settings"]) {
    await expect(section.getByRole("list", { name: label })).toBeVisible();
  }
  await expect(
    section.getByRole("list", { name: "Other settings" }).getByRole("listitem"),
  ).toHaveCount(12);
});

for (const [what, body] of [
  ["compose", COMPOSE],
  ["a stack", STACK],
  ["a hand-made service", SERVICE],
  ["an install that would lose its data", DATA_LOSS],
] as const) {
  test(`${what} with long names and paths fits a 375px screen`, async ({ page }) => {
    await expectInstallFits(page, body, what);
  });
}

test("readiness with every check failed, then all passed, fits", async ({ page }) => {
  let current: object = FAILED;
  await answer(page, { readiness: () => current });
  await page.goto(at("/settings/about"));
  const section = readinessSection(page);
  await expect(section).toContainText("Not ready. 5 checks failed.");
  await expect(section.getByRole("listitem").filter({ hasText: /^Failed:/ })).toHaveCount(5);
  for (const busy of ["12 running jobs", "3 changes to stacks or environments", "A restore", "A scheduled backup"]) {
    await expect(section).toContainText(busy);
  }
  await expect(section).toContainText("2 certificate orders");
  await expect(section).toContainText("40 agent updates");

  await expectNoSidewaysScroll(page, "every check failed");
  await expectSentencesWhole(section, "every check failed");
  await expectCodeBlocks(section, "every check failed");
  await expectCopyButtons(page, section, 1);
  const again = section.getByRole("button", { name: "Check again: update readiness" });
  await expectTouchTarget(again, "Check again");
  // The time wraps under the button.
  const button = await again.boundingBox();
  const time = section.locator("p").filter({ hasText: /^Checked / });
  await expectWhole(time, "the time of the check");
  const checked = await time.boundingBox();
  const beside = (checked?.x ?? 0) >= (button?.x ?? 0) + (button?.width ?? 0);
  const under = (checked?.y ?? 0) >= (button?.y ?? 0) + (button?.height ?? 0);
  expect(beside || under, "the time does not overlap the button").toBe(true);

  current = PASSED;
  await again.click();
  await expect(section).toContainText(`Ready to update to ${VERSION}.`);
  await expect(section.getByRole("listitem").filter({ hasText: /^Passed:/ })).toHaveCount(5);
  await expect(section.locator("pre")).toHaveCount(0);
  await expectNoSidewaysScroll(page, "every check passed");
  await expectSentencesWhole(section, "every check passed");
  expect(await sidewaysScrollers(section), "nothing scrolls sideways").toEqual([]);
  await expectTouchTarget(again, "Check again");
});

test("Check again keeps the focus and only reads", async ({ page }) => {
  await answer(page, { readiness: () => only(NOT_PULLED) });
  await page.goto(at("/settings/about"));
  const section = readinessSection(page);
  await expect(section).toContainText("Not ready. 1 check failed.");
  await expect(installSection(page)).toContainText("This install supports one-click updates.");

  const sent: string[] = [];
  page.on("request", (request) => {
    const { pathname } = new URL(request.url());
    // Every write is noted, and of the reads those of the settings: the bell and the health
    // stream read on their own.
    if (request.method() !== "GET" || pathname.includes("/api/settings/")) {
      sent.push(`${request.method()} ${pathname.replace(/^.*\/api\//, "/api/")}`);
    }
  });
  const again = section.getByRole("button", { name: "Check again: update readiness" });
  await again.focus();
  // The state of updates is read again too: the button of TierPlan updates follows it, and Last
  // update follows the record of the proxies and agents.
  const read = Promise.all([
    page.waitForResponse(/\/api\/settings\/install$/),
    page.waitForResponse(/\/api\/settings\/self-update$/),
    page.waitForResponse(/\/api\/settings\/self-update\/rollout$/),
    page.waitForResponse(/\/api\/settings\/update-readiness$/),
  ]);
  await page.keyboard.press("Enter");
  await read;
  await expect(section.locator('[role="status"]').last()).toHaveText(
    "Readiness checked. Not ready. 1 check failed.",
  );
  await expect(again).toBeFocused();
  expect(sent.sort()).toEqual([
    "GET /api/settings/install",
    "GET /api/settings/self-update",
    "GET /api/settings/self-update/rollout",
    "GET /api/settings/update-readiness",
  ]);
});

test("the focus stays on the download command when a new answer moves its check", async ({
  page,
}) => {
  let current = only(NOT_PULLED);
  await answer(page, { readiness: () => current });
  await page.goto(at("/settings/about"));
  const section = readinessSection(page);
  const items = section.getByRole("listitem");
  await expect(items.first()).toContainText("image isn't on this host yet");

  const copy = section.getByRole("button", { name: "Copy the download command" });
  await copy.focus();
  await expect(copy).toBeFocused();
  // The socket fails too now, and stands before the image. The button is pressed by the page, so
  // that the press does not take the focus.
  current = only(
    check("socket", "failed", { reason: "changes_refused" }),
    check("space", "failed", { reason: "not_enough_space", dir: "/data" }),
    NOT_PULLED,
  );
  await section
    .getByRole("button", { name: "Check again: update readiness" })
    .evaluate((el: HTMLElement) => el.click());
  await expect(section).toContainText("Not ready. 3 checks failed.");
  await expect(items.nth(2)).toContainText("image isn't on this host yet");
  await expect(copy).toBeFocused();

  // And back to the top.
  current = only(NOT_PULLED);
  await section
    .getByRole("button", { name: "Check again: update readiness" })
    .evaluate((el: HTMLElement) => el.click());
  await expect(section).toContainText("Not ready. 1 check failed.");
  await expect(items.first()).toContainText("image isn't on this host yet");
  await expect(copy).toBeFocused();
});

test("the test server reads itself as unknown to its engine, with no error", async ({ page }) => {
  await page.goto(at("/settings/about"));
  const shape = installSection(page);
  // TierPlan runs on the host's Docker here and manages another engine.
  await expect(shape).toContainText("This TierPlan install is unmanaged.");
  await expect(shape).toContainText(
    /The Docker engine at \S*docker\.sock doesn't know TierPlan's container\./,
  );
  await expect(shape).toContainText(
    "There's no manual command, because this build isn't a TierPlan release.",
  );
  const ready = readinessSection(page);
  await expect(ready).toContainText("There's nothing to update to.");
  // All five checks, the ones that passed too (D-16).
  await expect(
    ready.getByRole("listitem").filter({ hasText: /^(Failed|Not checked|Passed):/ }),
  ).toHaveCount(5);
  for (const section of [shape, ready]) {
    await expect(section.getByRole("alert")).toHaveCount(0);
  }
  await expectNoSidewaysScroll(page, "About of the test server");
  await expectSentencesWhole(shape, "the install of the test server");
  await expectSentencesWhole(ready, "the readiness of the test server");
});
