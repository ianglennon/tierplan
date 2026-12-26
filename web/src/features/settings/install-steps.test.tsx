// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { focusManager, onlineManager, QueryClientProvider, useQuery } from "@tanstack/react-query";
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { queryClient } from "@/api/query-client";
import { IDLE_POLL_MS, releasesQuery } from "@/api/releases";
import { InstallShape } from "@/features/settings/install-shape";
import { useSelfUpdateRefresh } from "@/features/settings/use-self-update-refresh";
import "@/i18n";
import { settled, waitUnderFakeClock } from "@/test-settle";

// The manual steps of "How TierPlan was installed" on Settings > About (SELF-01; D-09 to D-14, D-37,
// D-38, D-44, D-49, D-53). The words are the UI spec's, written out in full. The commands are made up
// here: the page shows what the server sends and builds none.

const SOCKET = "/var/run/docker.sock";
const IMAGE = `ghcr.io/ianglennon/tierplan:0.5.0@sha256:${"0123456789abcdef".repeat(4)}`;

type StepBody = { kind: string; command: string; network: string; files: string[] };
const step = (kind: string, command: string, over: Partial<StepBody> = {}): StepBody => ({
  kind,
  command,
  network: "",
  files: [],
  ...over,
});

const MANUAL = {
  version: "v0.5.0",
  skipped: false,
  block: "update",
  steps: [] as StepBody[],
  oldName: "",
  restartPolicy: "",
  scaleDown: "",
  scaleUp: "",
  missingEnv: [] as string[],
  missingOptions: [] as string[],
  dataDir: "/data",
  fileService: "",
};
const manual = (over: Partial<typeof MANUAL>) => ({ ...MANUAL, ...over });

const reason = (code: string) => ({ code, node: "swarm-01", dir: "/data", path: "" });
const capability = (...codes: string[]) => ({
  verdict: codes.length === 0 ? "yes" : "no",
  reasons: codes.map(reason),
  partial: false,
});

const INSTALL = {
  reason: "",
  socketPath: SOCKET,
  stack: "",
  project: "",
  service: "",
  container: "tierplan",
  node: null as { name: string; role: string } | null,
  projectDir: "",
  image: "ghcr.io/ianglennon/tierplan:0.4.0",
  capability: capability(),
  noCommand: "",
};

const BACKUP = "docker exec -i tierplan tierplan backup --out - > tierplan-backup.tierplan";
const TASK_BACKUP =
  'docker exec -i "$(docker ps -q --filter label=com.docker.swarm.service.name=infra_tierplan)" tierplan backup --out - > tierplan-backup.tierplan';
// Lines, two spaces in a value, quotes and a dollar sign: what a copy must keep as it is.
const RUN = `docker run -d \\
  --name tierplan \\
  -e TIERPLAN_ENCRYPTION_KEY="\${SET_TIERPLAN_ENCRYPTION_KEY?type the value of TIERPLAN_ENCRYPTION_KEY}" \\
  --label 'note=two  spaces, $HOME and "quotes"' \\
  ${IMAGE}`;

const RUN_STEPS = [
  step("backup", BACKUP),
  step("pull", `docker pull ${IMAGE}`),
  step("stop", "docker stop tierplan"),
  step("restart_off", "docker update --restart=no tierplan"),
  step("rename", "docker rename tierplan tierplan-v0.4.0"),
  step("run", RUN),
  step("connect", "docker network connect backend tierplan", { network: "backend" }),
  step("connect", "docker network connect edge tierplan", { network: "edge" }),
  step("logs", "docker logs --tail 100 tierplan"),
];
const DOCKER_RUN = {
  ...INSTALL,
  shape: "docker_run",
  manual: manual({ steps: RUN_STEPS, oldName: "tierplan-v0.4.0", restartPolicy: "unless-stopped" }),
};
// The run step without the restart_off one, and with things the command lacks.
const NO_POLICY = {
  ...DOCKER_RUN,
  manual: manual({
    steps: RUN_STEPS.filter((s) => s.kind !== "restart_off"),
    oldName: "tierplan-v0.4.0",
    restartPolicy: "no",
    missingEnv: ["TIERPLAN_ENCRYPTION_KEY", "HTTPS_PROXY"],
    missingOptions: ["--memory", "--label com.example.note"],
  }),
};

const composeSteps = (files: string[]) => [
  step("backup", BACKUP),
  step("edit_image", `image: ${IMAGE}`, { files }),
  step("compose_pull", "docker compose -p ops pull tierplan"),
  step("compose_up", "docker compose -p ops up -d --no-deps tierplan"),
  step("logs", "docker compose -p ops logs --tail 100 tierplan"),
];
const COMPOSE_FILE = "/srv/ops/compose.yaml";
const COMPOSE = {
  ...INSTALL,
  shape: "compose",
  project: "ops",
  service: "tierplan",
  container: "ops-tierplan-1",
  projectDir: "/srv/ops",
  manual: manual({ steps: composeSteps([COMPOSE_FILE]), fileService: "tierplan" }),
};
const COMPOSE_NO_FILE = {
  ...COMPOSE,
  manual: manual({ steps: composeSteps([]), fileService: "tierplan" }),
};

const MANAGER = { name: "swarm-01", role: "manager" };
const STACK = {
  ...INSTALL,
  shape: "swarm_stack",
  stack: "infra",
  service: "infra_tierplan",
  container: "infra_tierplan.1.abc",
  node: MANAGER,
  manual: manual({
    fileService: "tierplan",
    scaleDown: "docker service scale infra_tierplan=0",
    scaleUp: "docker service scale infra_tierplan=1",
    steps: [
      step("backup", TASK_BACKUP),
      step("edit_image", `image: ${IMAGE}`),
      step("stack_deploy", "docker stack deploy -c STACK_FILE infra"),
      step("logs", "docker service logs --tail 100 infra_tierplan"),
    ],
  }),
};
const SERVICE = {
  ...INSTALL,
  shape: "swarm_service",
  service: "tierplan",
  container: "tierplan.1.abc",
  node: MANAGER,
  manual: manual({
    scaleDown: "docker service scale tierplan=0",
    scaleUp: "docker service scale tierplan=1",
    steps: [
      step("backup", TASK_BACKUP),
      step("service_update", `docker service update --update-order stop-first --image ${IMAGE} x`),
      step("logs", "docker service logs --tail 100 tierplan"),
    ],
  }),
};

const FRESH_STEPS = [step("backup", BACKUP), step("new_install", IMAGE), step("restore", "")];
const FRESH = {
  ...DOCKER_RUN,
  capability: capability("data_not_mounted"),
  manual: manual({ block: "fresh_install", steps: FRESH_STEPS }),
};
const FRESH_RM = {
  ...FRESH,
  capability: capability("auto_remove", "data_anonymous"),
};
// Data in memory is emptied by a stop, the key file with it (WR-C4).
const FRESH_TMPFS = { ...FRESH, capability: capability("data_tmpfs") };
const FRESH_RM_TMPFS = { ...FRESH, capability: capability("auto_remove", "data_tmpfs") };
// --rm with the data on a named volume or a bind mount: nothing is wrong with the data (WR-C3).
const FRESH_RM_ONLY = { ...FRESH, capability: capability("auto_remove") };
const FRESH_STACK = { ...STACK, capability: capability("data_anonymous"), manual: FRESH.manual };
const FRESH_STACK_TMPFS = { ...FRESH_STACK, capability: capability("data_tmpfs") };

const IMAGE_ONLY = manual({ block: "image_only", steps: [step("image_ref", IMAGE)] });
const UNMANAGED = {
  ...INSTALL,
  shape: "unmanaged",
  reason: "not_in_container",
  container: "",
  capability: capability("unmanaged"),
  manual: IMAGE_ONLY,
};
const UNREADABLE = {
  ...INSTALL,
  shape: "unreadable",
  reason: "engine_unreachable",
  container: "",
  capability: { verdict: "unknown", reasons: [], partial: true },
  manual: IMAGE_ONLY,
};
// A known shape whose data volume could not be read: the image and nothing else.
const RUN_UNREAD = {
  ...DOCKER_RUN,
  capability: { verdict: "unknown", reasons: [], partial: true },
  manual: IMAGE_ONLY,
};
const SKIPPED = { ...DOCKER_RUN, manual: { ...DOCKER_RUN.manual, skipped: true } };
const NEWER_STEP = {
  ...COMPOSE,
  manual: manual({
    steps: [step("backup", BACKUP), step("warm_cache", "tierplan warm"), step("wait", "")],
  }),
};
const without = (noCommand: string) => ({ ...DOCKER_RUN, manual: null, noCommand });

const NO_COMMAND = [
  ["up_to_date", "There's no manual command, because TierPlan is up to date."],
  [
    "none_offered",
    "There's no manual command, because no newer release is offered. See TierPlan updates above.",
  ],
  [
    "check_off",
    "There's no manual command, because checking for new releases is off. Without it, TierPlan has no verified version to name.",
  ],
  ["not_release", "There's no manual command, because this build isn't a TierPlan release."],
  [
    "other_source",
    "There's no manual command, because this build's source isn't the TierPlan repository.",
  ],
  [
    "never_checked",
    "There's no manual command yet, because TierPlan hasn't checked for new releases.",
  ],
  [
    "never_succeeded",
    "There's no manual command, because TierPlan hasn't been able to check for new releases.",
  ],
  [
    "release_unreadable",
    "TierPlan couldn't read the release information, so it can't name a version. Choose Check again under Update readiness.",
  ],
  ["a_code_from_a_newer_server", "There's no manual command."],
] as const;

const EVERY_BODY = [
  DOCKER_RUN,
  NO_POLICY,
  COMPOSE,
  COMPOSE_NO_FILE,
  STACK,
  SERVICE,
  FRESH,
  FRESH_RM,
  FRESH_STACK,
  UNMANAGED,
  FRESH_RM_ONLY,
  FRESH_TMPFS,
  FRESH_RM_TMPFS,
  FRESH_STACK_TMPFS,
  UNREADABLE,
  RUN_UNREAD,
  SKIPPED,
  NEWER_STEP,
  ...NO_COMMAND.map(([code]) => without(code)),
];

// The words of the steps.
const PASSPHRASE =
  "The command waits for a passphrase and shows no prompt. Type at least 16 characters and press Enter. What you type shows on screen. If TIERPLAN_BACKUP_PASSPHRASE_FILE is set, it reads that file instead.";
const CHECK_BACKUP =
  "Check that it ended without an error and that tierplan-backup.tierplan isn't empty. A backup doesn't hold the master key: also keep a copy of tierplan.key from /data, or your TIERPLAN_ENCRYPTION_KEY value if you set one.";
const DOWNLOAD = "> Or download a backup in Settings > Backup";
const RESTARTS = "TierPlan restarts, so this page is unavailable for a short time.";
const CODE = "[code]";
const backupOutline = (runOn?: string) => [
  "Back up TierPlan",
  ...(runOn ? [`Run this on ${runOn}.`] : []),
  PASSPHRASE,
  CODE,
  CHECK_BACKUP,
  DOWNLOAD,
];
const stopOutline = (run: number) => [
  "Stop the old container",
  `Finish step ${run} first. TierPlan is unavailable until the new container starts.`,
  CODE,
];
const RENAME = ["Rename the old container", CODE, "Keep it. It is your way back."];
const REBUILT =
  "TierPlan rebuilt this command from what it could read. It may not match the one you first used.";
const RUN_LOGS = [
  "Check that it started",
  CODE,
  "Look for errors.",
  "When the new version works, you can remove the old container with docker rm tierplan-v0.4.0. Don't add -v.",
];
const LOGS = ["Check that it started", CODE, "Look for errors."];
const WARNING_FRESH = "Don't replace this container. A new one would start without your data.";
const WARNING_RM = "Stopping it deletes it, so take the backup while it runs.";
// A value typed over its guard and left in the double quotes would be expanded by the shell.
const REPLACE = `In the command, replace each "\${SET_…}" part, its double quotes included, with the value in single quotes, as in -e NAME='value'.`;
const WARNING_TMPFS =
  "Stopping it empties /data, so take the backup and copy tierplan.key while it runs.";
const WARNING_RM_ONLY =
  "Don't stop this container until you have checked the backup. It was started with --rm, so stopping it deletes it.";
const FRESH_OUTLINE = (runOn?: string) => [
  backupOutline(runOn),
  [
    "Start a new install from this image, with a new, empty named volume at /data",
    CODE,
    // A swarm replaces a task that is stopped by hand, so a service is scaled to 0.
    runOn
      ? "To use the same port, scale this service to 0 first, but only after you have checked the backup file."
      : "To use the same port, stop this install first, but only after you have checked the backup file.",
  ],
  [
    "Restore the backup",
    "Open the new install and choose Restore from a backup during setup.",
    "> Restoring a backup (opens in a new tab)",
  ],
];
const IMAGE_ONLY_OUTLINE = [
  [
    "The image to move to",
    CODE,
    "Take a backup first, in Settings > Backup, and keep tierplan.key.",
    "> How to upgrade TierPlan (opens in a new tab)",
  ],
];
const INTRO_HOST = "Run these on the host where TierPlan runs.";
const INTRO_FOLDER =
  "Run these on the host where TierPlan runs, in the folder that holds your compose file.";
const INTRO_SWARM =
  "Run the backup on swarm-01, where TierPlan runs. Run the other commands on a manager.";
const INTRO_FRESH = "Run the backup on the host where TierPlan runs.";
const INTRO_IMAGE = "TierPlan can't write steps for this install. This is the image to move to.";
const OLDER = "An older TierPlan won't start on a database that a newer one has changed.";

// What the section above the install one reads: the release on offer.
const CHECKED_AT = "2026-12-20T10:00:00Z";
const RELEASES = {
  enabled: true,
  storedEnabled: true,
  locked: false,
  running: "v0.4.0",
  unavailableReason: "",
  offer: { version: "v0.5.0" } as { version: string } | null,
  skip: null as { version: string; userName: string; at: string } | null,
  blocked: null as { version: string; reason: string } | null,
  lastErrorCode: "",
  lastCheckAt: CHECKED_AT as string | undefined,
  lastOkAt: CHECKED_AT as string | undefined,
  checking: false,
};
const SKIP = { version: "v0.5.0", userName: "Ada", at: CHECKED_AT };

let installAnswer: () => Response | Promise<Response>;
let releases: typeof RELEASES;
let reads: { install: number; releases: number };

beforeEach(() => {
  installAnswer = () => Response.json(DOCKER_RUN);
  releases = RELEASES;
  reads = { install: 0, releases: 0 };
  queryClient.setDefaultOptions({ queries: { retry: false } });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      if (path === "/api/settings/install") {
        reads.install += 1;
        return installAnswer();
      }
      if (path === "/api/settings/releases") {
        reads.releases += 1;
        return Response.json(releases);
      }
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  queryClient.clear();
});

// The section in a router, for its link to Settings > Backup.
function renderSection(component: () => React.ReactNode = InstallShape) {
  const root = createRootRoute({ component });
  const backup = createRoute({
    getParentRoute: () => root,
    path: "/settings/backup",
    component: () => null,
  });
  const router = createRouter({
    routeTree: root.addChildren([backup]),
    history: createMemoryHistory({ initialEntries: ["/"] }),
  });
  return render(
    <QueryClientProvider client={queryClient}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
}

// Draws the section for an answer and waits for its capability block.
async function drawn(body: object) {
  installAnswer = () => Response.json(body);
  renderSection();
  await screen.findByRole("heading", { name: "One-click update" });
}

const section = () => screen.getByRole("region", { name: "How TierPlan was installed" });
const text = () => section().textContent ?? "";
const follows = (a: Node, b: Node) =>
  Boolean(a.compareDocumentPosition(b) & Node.DOCUMENT_POSITION_FOLLOWING);
const stepList = () => section().querySelector("ol") as HTMLOListElement;
const stepItems = () => Array.from(stepList().children) as HTMLElement[];
// What one step shows, from top to bottom: its sentences, its code block, a list of names and the
// links that stand alone.
const outline = (item: HTMLElement) =>
  Array.from(item.querySelectorAll("p, pre, ul, a"))
    .filter((el) => !el.parentElement?.closest("p, ul"))
    .map((el) => {
      if (el.tagName === "PRE") return CODE;
      if (el.tagName === "UL")
        return `- ${Array.from(el.children, (c) => c.textContent).join(" ")}`;
      return el.tagName === "A" ? `> ${el.textContent}` : el.textContent;
    });
const outlines = () => stepItems().map(outline);
const codes = () => Array.from(section().querySelectorAll("pre code"), (c) => c.textContent);
const commandsOf = (body: { manual: typeof MANUAL }) =>
  body.manual.steps.map((s) => s.command).filter((c) => c !== "");
const buttons = () =>
  within(section())
    .queryAllByRole("button")
    .map((b) => b.getAttribute("aria-label") ?? b.textContent);
const warning = () => {
  const icon = section().querySelector("svg.lucide-triangle-alert");
  if (!icon) return null;
  expect(icon.getAttribute("aria-hidden")).toBe("true");
  const box = icon.parentElement as HTMLElement;
  // A box, not an alert: it is not announced on load.
  expect(box.getAttribute("role")).toBeNull();
  expect(box.className).toContain("border");
  expect(follows(box, stepList())).toBe(true);
  return Array.from(box.querySelectorAll("p"), (p) => p.textContent);
};
const goingBack = () => screen.queryByRole("heading", { name: "Going back" });
const afterSteps = () => {
  const block = goingBack()?.parentElement as HTMLElement;
  expect(follows(stepList(), block)).toBe(true);
  return Array.from(block.querySelectorAll("p, li"), (el) => el.textContent);
};

describe("How TierPlan was installed: the manual steps of each install", () => {
  it.each([
    {
      name: "docker run",
      body: DOCKER_RUN,
      intro: INTRO_HOST,
      warns: ["Check the command in step 6 before you run step 3."],
      steps: [
        backupOutline(),
        ["Pull the new image", CODE],
        stopOutline(6),
        [
          "Stop the old container from starting again",
          CODE,
          "Without this, Docker can start the old container again after a reboot, on the same data. Its restart policy was unless-stopped.",
        ],
        RENAME,
        ["Start the new container", REBUILT, CODE],
        ["Connect the network backend", CODE],
        ["Connect the network edge", CODE],
        RUN_LOGS,
      ],
      back: true,
    },
    {
      name: "a compose project",
      body: COMPOSE,
      intro: INTRO_HOST,
      warns: null,
      steps: [
        backupOutline(),
        [
          "Set this image in your compose file",
          "Change only the image line of the tierplan service.",
          "TierPlan was started from this file. The path may be on another machine or belong to another tool:",
          COMPOSE_FILE,
          CODE,
        ],
        ["Pull the new image", CODE],
        ["Start the new version", RESTARTS, CODE],
        LOGS,
      ],
      back: true,
    },
    {
      name: "a compose project whose file is not known",
      body: COMPOSE_NO_FILE,
      intro: INTRO_FOLDER,
      warns: null,
      steps: [
        backupOutline(),
        [
          "Set this image in your compose file",
          "Change only the image line of the tierplan service.",
          "TierPlan can't name the file this was started from.",
          CODE,
        ],
        ["Pull the new image", CODE],
        ["Start the new version", RESTARTS, CODE],
        LOGS,
      ],
      back: true,
    },
    {
      name: "a swarm stack",
      body: STACK,
      intro: INTRO_SWARM,
      warns: null,
      steps: [
        backupOutline("swarm-01"),
        [
          "Set this image in your stack file",
          "Change only the image line of the tierplan service.",
          CODE,
        ],
        [
          "Deploy the stack",
          `Replace STACK_FILE with the path of your stack file. Keep the update order at stop-first, so two TierPlans never share the database. ${RESTARTS}`,
          CODE,
        ],
        LOGS,
      ],
      back: true,
    },
    {
      name: "a swarm service made by hand",
      body: SERVICE,
      intro: INTRO_SWARM,
      warns: null,
      steps: [backupOutline("swarm-01"), ["Update the service", RESTARTS, CODE], LOGS],
      back: true,
    },
    {
      name: "an install whose data would not carry over",
      body: FRESH,
      intro: INTRO_FRESH,
      warns: [WARNING_FRESH],
      steps: FRESH_OUTLINE(),
      back: false,
    },
    {
      name: "one that was started with --rm",
      body: FRESH_RM,
      intro: INTRO_FRESH,
      warns: [WARNING_FRESH, WARNING_RM],
      steps: FRESH_OUTLINE(),
      back: false,
    },
    {
      name: "one that was started with --rm and keeps its data",
      body: FRESH_RM_ONLY,
      intro: INTRO_FRESH,
      warns: [WARNING_RM_ONLY],
      steps: FRESH_OUTLINE(),
      back: false,
    },
    {
      name: "a swarm service whose data would not carry over",
      body: FRESH_STACK,
      intro: INTRO_FRESH,
      warns: [WARNING_FRESH],
      steps: FRESH_OUTLINE("swarm-01"),
      back: false,
    },
    {
      name: "one whose data is in memory",
      body: FRESH_TMPFS,
      intro: INTRO_FRESH,
      warns: [WARNING_FRESH, WARNING_TMPFS],
      steps: FRESH_OUTLINE(),
      back: false,
    },
    {
      name: "one with its data in memory and --rm",
      body: FRESH_RM_TMPFS,
      intro: INTRO_FRESH,
      warns: [WARNING_FRESH, WARNING_TMPFS, WARNING_RM],
      steps: FRESH_OUTLINE(),
      back: false,
    },
    {
      name: "a swarm service whose data is in memory",
      body: FRESH_STACK_TMPFS,
      intro: INTRO_FRESH,
      warns: [WARNING_FRESH, WARNING_TMPFS],
      steps: FRESH_OUTLINE("swarm-01"),
      back: false,
    },
    {
      name: "an unmanaged install",
      body: UNMANAGED,
      intro: INTRO_IMAGE,
      warns: null,
      steps: IMAGE_ONLY_OUTLINE,
      back: false,
    },
    {
      name: "an install that could not be read",
      body: UNREADABLE,
      intro: INTRO_IMAGE,
      warns: null,
      steps: IMAGE_ONLY_OUTLINE,
      back: false,
    },
    {
      name: "a docker run install whose data volume could not be read",
      body: RUN_UNREAD,
      intro: INTRO_IMAGE,
      warns: null,
      steps: IMAGE_ONLY_OUTLINE,
      back: false,
    },
  ])("shows $name its own steps, in order", async ({ body, intro, warns, steps, back }) => {
    await drawn(body);
    const heading = screen.getByRole("heading", { name: "Update by hand to v0.5.0" });
    expect(heading.tagName).toBe("H3");
    const introLine = section().querySelector("[data-slot=manual-intro]") as HTMLElement;
    expect(introLine.textContent).toBe(intro);
    expect(follows(heading, introLine)).toBe(true);
    expect(follows(introLine, stepList())).toBe(true);
    expect(outlines()).toEqual(steps);
    expect(warning()).toEqual(warns);
    expect(goingBack() !== null).toBe(back);
    // Each command is shown as the server wrote it, byte for byte.
    expect(codes()).toEqual(commandsOf(body));
    expect(text()).not.toContain("settings.");
  });

  it("stands after the capability block, behind a separator", async () => {
    await drawn(DOCKER_RUN);
    const line = section().querySelector('[data-slot="separator"]') as HTMLElement;
    expect(follows(screen.getByRole("heading", { name: "One-click update" }), line)).toBe(true);
    expect(follows(line, screen.getByRole("heading", { name: "Update by hand to v0.5.0" }))).toBe(
      true,
    );
  });

  it("computes the step numbers from the list, and names what the command lacks above it", async () => {
    await drawn(NO_POLICY);
    expect(warning()).toEqual([
      "Finish the command in step 5 before you run step 3. TierPlan couldn't fill in all of it.",
    ]);
    expect(outlines()[2]).toEqual(stopOutline(5));
    expect(outlines()[4]).toEqual([
      "Start the new container",
      "This is not a complete command.",
      "TierPlan couldn't fill in:",
      "Environment variables (values are never shown)",
      "- TIERPLAN_ENCRYPTION_KEY HTTPS_PROXY",
      REPLACE,
      "Other settings",
      "- --memory --label com.example.note",
      CODE,
    ]);
    expect(text()).not.toContain("rebuilt this command");
    const env = screen.getByRole("list", {
      name: "Environment variables (values are never shown)",
    });
    expect(env.className).toContain("flex-wrap");
    for (const name of within(env).getAllByRole("listitem")) {
      expect(name.className).toContain("break-all");
      expect(name.className).toContain("font-mono");
    }
  });

  it.each([
    ["missingEnv", "Environment variables (values are never shown)", "Other settings"],
    ["missingOptions", "Other settings", "Environment variables (values are never shown)"],
  ])("draws only the list that has something in it: %s", async (field, drawnList, emptyList) => {
    await drawn({ ...DOCKER_RUN, manual: { ...DOCKER_RUN.manual, [field]: ["SOMETHING"] } });
    expect(screen.getByRole("list", { name: drawnList })).toBeTruthy();
    expect(screen.queryByRole("list", { name: emptyList })).toBeNull();
    expect(text()).not.toContain(emptyList);
    // Only a variable has a part in the command to type a value over.
    expect(text().includes(REPLACE)).toBe(field === "missingEnv");
    expect(warning()?.[0]).toMatch(/^Finish the command in step 6 /);
  });

  const ANONYMOUS = "Your data is on an anonymous volume";

  it("says for an anonymous volume that docker run mounts it by name", async () => {
    await drawn({ ...DOCKER_RUN, capability: capability("data_anonymous") });
    expect(outlines()[5]).toEqual([
      "Start the new container",
      REBUILT,
      CODE,
      `${ANONYMOUS}, which this command mounts by name. Don't remove the old container with -v.`,
    ]);
  });

  it("says for an anonymous volume what compose must not do", async () => {
    await drawn({ ...COMPOSE, capability: capability("data_anonymous") });
    expect(outlines()[1]?.slice(-2)).toEqual([
      CODE,
      `${ANONYMOUS}. Don't run docker compose down or use --renew-anon-volumes, or the new container won't get the data.`,
    ]);
    expect(text().split(ANONYMOUS)).toHaveLength(2);
  });

  it("names no node where the server could not name one", async () => {
    await drawn({ ...STACK, node: null });
    expect(section().querySelector("[data-slot=manual-intro]")?.textContent).toBe(
      "Run the backup on the host where TierPlan runs. Run the other commands on a manager.",
    );
    expect(outlines()[0]).toEqual(backupOutline());
  });

  it("draws a step it does not know with its command and no caption", async () => {
    await drawn(NEWER_STEP);
    expect(outlines()).toEqual([backupOutline(), [CODE]]);
    expect(codes()).toEqual([BACKUP, "tierplan warm"]);
    expect(buttons()).toContain("Copy the command of step 2");
    expect(text()).not.toContain("warm_cache");
  });

  it("says that a skipped version's steps are here all the same", async () => {
    await drawn(SKIPPED);
    const line = screen.getByText("You skipped this version. The steps are here if you want it.");
    expect(line.className).toContain("text-muted-foreground");
    expect(follows(screen.getByRole("heading", { name: "Update by hand to v0.5.0" }), line)).toBe(
      true,
    );
    expect(stepItems()).toHaveLength(9);
  });

  it.each(NO_COMMAND)("says why there is no command for %s", async (code, sentence) => {
    await drawn(without(code));
    expect(screen.getByText(sentence)).toBeTruthy();
    expect(section().querySelector("ol, pre")).toBeNull();
    expect(screen.queryByRole("heading", { name: /Update by hand/ })).toBeNull();
    expect(section().querySelector('[data-slot="separator"]')).not.toBeNull();
    expect(buttons()).toEqual([]);
    expect(text()).not.toContain("settings.");
  });
});

// A new task of a service that is not pinned can start where the data is not (CR-C1). The command is
// not changed (D-11): the box says what to do before the step that makes the new task.
const pinBefore = (step: number, verb: "add" | "check that") =>
  `Before you run step ${step}, ${verb === "add" ? "add a placement constraint that keeps" : "check that a placement constraint keeps"} the service on swarm-01, unless its volume is one that every node can reach. Without one, swarm can start the new TierPlan on another node, with an empty volume.`;
const oneReplica = (step: number) =>
  `Before you run step ${step}, make it a replicated service with 1 replica. TierPlan's database allows one writer.`;

describe("How TierPlan was installed: a swarm service that the update could move", () => {
  it.each([
    ["a stack that is not pinned", STACK, ["swarm_not_pinned"], [pinBefore(3, "add")]],
    ["a service that is not pinned", SERVICE, ["swarm_not_pinned"], [pinBefore(2, "add")]],
    ["a stack on a worker", STACK, ["swarm_worker"], [pinBefore(3, "check that")]],
    ["a service on a worker", SERVICE, ["swarm_worker"], [pinBefore(2, "check that")]],
    ["a stack without one replica", STACK, ["swarm_replicas"], [oneReplica(3)]],
    [
      "a service with both, in the server's order",
      SERVICE,
      ["swarm_replicas", "swarm_not_pinned"],
      [oneReplica(2), pinBefore(2, "add")],
    ],
  ])("warns before the steps of %s", async (_name, body, reasons, lines) => {
    await drawn({ ...body, capability: capability(...reasons) });
    expect(warning()).toEqual(lines);
    // The command is the server's, as it was.
    expect(codes()).toEqual(commandsOf(body));
  });

  it("says only not to replace it where the data would not carry over", async () => {
    await drawn({ ...FRESH_STACK, capability: capability("swarm_not_pinned", "data_anonymous") });
    expect(warning()).toEqual([WARNING_FRESH]);
  });

  it("draws no box where no step makes a new task", async () => {
    await drawn({ ...STACK, capability: capability("swarm_not_pinned"), manual: IMAGE_ONLY });
    expect(warning()).toBeNull();
  });
});

describe("How TierPlan was installed: going back", () => {
  it("lists the five steps for docker run, with the commands as code and nothing to copy", async () => {
    await drawn(DOCKER_RUN);
    expect(goingBack()?.tagName).toBe("H4");
    expect(afterSteps()).toEqual([
      OLDER,
      "Stop the new container and remove it: docker stop tierplan, then docker rm tierplan.",
      "Restore the database snapshot. See Rolling back (opens in a new tab).",
      "Rename the old container back: docker rename tierplan-v0.4.0 tierplan.",
      "Put its restart policy back: docker update --restart=unless-stopped tierplan.",
      "Start it: docker start tierplan.",
    ]);
    const block = goingBack()?.parentElement as HTMLElement;
    expect(block.querySelector("ol")?.className).toContain("list-decimal");
    expect(Array.from(block.querySelectorAll("code"), (c) => c.textContent)).toEqual([
      "docker stop tierplan",
      "docker rm tierplan",
      "docker rename tierplan-v0.4.0 tierplan",
      "docker update --restart=unless-stopped tierplan",
      "docker start tierplan",
    ]);
    expect(block.querySelector("code")?.className).toContain("wrap-anywhere");
    expect(block.querySelector("button, pre")).toBeNull();
  });

  it("leaves the restart policy out when there was none", async () => {
    await drawn(NO_POLICY);
    expect(afterSteps()).toHaveLength(5);
    expect(text()).not.toContain("restart policy");
  });

  // TierPlan is stopped before the snapshot is copied over its database (docs/upgrade.md, Rolling back).
  // The commands above start with the backup, which run again with TierPlan stopped would empty the
  // file it wrote before the upgrade, and a floating tag is not the old version (WR-C5).
  it("asks compose for the pull and up commands only", async () => {
    await drawn(COMPOSE);
    const said = afterSteps().join(" ");
    expect(said).not.toContain("the same commands");
    expect(said).not.toContain("old image line");
  });

  it.each([
    [
      "compose",
      COMPOSE,
      `${OLDER} Stop TierPlan with docker stop ops-tierplan-1, restore the database snapshot, then set the image line to the old version, by its exact number or digest, and run the pull and up commands again. See Rolling back (opens in a new tab).`,
      ["docker stop ops-tierplan-1"],
    ],
    [
      "a stack",
      STACK,
      `${OLDER} Scale the service to 0 on a manager with docker service scale infra_tierplan=0, restore the database snapshot, then set the image line to the old version, by its exact number or digest, and deploy again. See Rolling back (opens in a new tab).`,
      ["docker service scale infra_tierplan=0"],
    ],
    [
      "a service made by hand",
      SERVICE,
      `${OLDER} Scale the service to 0 on a manager with docker service scale tierplan=0, restore the database snapshot, update the service to the old version, by its exact number or digest, then scale it to 1 with docker service scale tierplan=1. See Rolling back (opens in a new tab).`,
      ["docker service scale tierplan=0", "docker service scale tierplan=1"],
    ],
  ])("says it in one paragraph for %s", async (_shape, body, sentence, commands) => {
    await drawn(body);
    expect(afterSteps()).toEqual([sentence]);
    const block = goingBack()?.parentElement as HTMLElement;
    expect(Array.from(block.querySelectorAll("code"), (c) => c.textContent)).toEqual(commands);
    expect(block.querySelector("button, pre")).toBeNull();
  });

  // The name of a service is from a label, which can hold anything (T-51-26).
  it("shows the scale commands as the server quoted them", async () => {
    const down = "docker service scale 'x; touch pwned #'=0";
    const up = "docker service scale 'x; touch pwned #'=1";
    await drawn({
      ...SERVICE,
      service: "x; touch pwned #",
      manual: { ...SERVICE.manual, scaleDown: down, scaleUp: up },
    });
    const block = goingBack()?.parentElement as HTMLElement;
    expect(Array.from(block.querySelectorAll("code"), (c) => c.textContent)).toEqual([down, up]);
  });
});

describe("How TierPlan was installed: links, copy buttons and long content", () => {
  const DOCS = "https://github.com/ianglennon/tierplan/blob/main/docs";

  it.each([
    ["Rolling back", DOCKER_RUN, `${DOCS}/upgrade.md#rolling-back`],
    ["Restoring a backup", FRESH, `${DOCS}/backup.md#restoring`],
    ["How to upgrade TierPlan", UNMANAGED, `${DOCS}/upgrade.md`],
  ])("opens %s in a new tab", async (name, body, href) => {
    await drawn(body);
    // jsdom drops the space of the hidden words from the name; a browser keeps it, as the text does.
    const link = screen.getByRole("link", {
      name: new RegExp(`^${name} ?\\(opens in a new tab\\)$`),
    });
    expect(link.textContent).toBe(`${name} (opens in a new tab)`);
    expect(link.getAttribute("href")).toBe(href);
    expect(link.getAttribute("target")).toBe("_blank");
    expect(link.getAttribute("rel")).toBe("noopener noreferrer");
  });

  it.each([
    ["Or download a backup in Settings > Backup", DOCKER_RUN],
    ["Settings > Backup", UNMANAGED],
  ])("links %s to the backup settings of this install", async (name, body) => {
    await drawn(body);
    const link = screen.getByRole("link", { name });
    expect(link.getAttribute("href")).toBe("/settings/backup");
    expect(link.getAttribute("target")).toBeNull();
  });

  it.each([
    [
      "docker run",
      DOCKER_RUN,
      [
        "the backup command",
        "the pull command",
        "the stop command",
        "the restart policy command",
        "the rename command",
        "the new container command",
        "the network command for backend",
        "the network command for edge",
        "the log command",
      ],
    ],
    [
      "compose",
      COMPOSE,
      [
        "the backup command",
        "the image line",
        "the pull command",
        "the up command",
        "the log command",
      ],
    ],
    [
      "a stack",
      STACK,
      ["the backup command", "the image line", "the stack deploy command", "the log command"],
    ],
    ["a service", SERVICE, ["the backup command", "the service update command", "the log command"]],
    ["a fresh install", FRESH, ["the backup command", "the image reference"]],
    ["the image alone", UNMANAGED, ["the image reference"]],
  ])("gives every copy button of %s a name of its own", async (_shape, body, labels) => {
    await drawn(body);
    expect(buttons()).toEqual(labels.map((label) => `Copy ${label}`));
    expect(new Set(buttons()).size).toBe(labels.length);
  });

  it("wraps long names and paths, and lets every ancestor of a code block shrink", async () => {
    const network = "n".repeat(255);
    const file = `/srv/${"d".repeat(250)}/compose.yaml`;
    const steps = [
      ...composeSteps([file]),
      step("connect", "docker network connect x y", { network }),
    ];
    await drawn({ ...COMPOSE, manual: manual({ steps }) });
    expect(screen.getByText(file).className).toContain("break-all");
    expect(screen.getByText(file).className).toContain("font-mono");
    expect(screen.getByText(`Connect the network ${network}`).className).toContain("wrap-anywhere");
    for (const item of [stepList(), ...stepItems()]) expect(item.className).toContain("min-w-0");
    for (const pre of section().querySelectorAll("pre")) {
      // From the block that CopyableCode draws up to the section: each flex column may shrink.
      for (let el = pre.closest("section"); el && el !== section(); el = el.parentElement) {
        if (/\bflex\b/.test(el.className)) expect(el.className).toContain("min-w-0");
      }
    }
    expect(section().querySelector("[title], .truncate")).toBeNull();
  });

  it.each(EVERY_BODY.map((body, i) => [i, body] as const))(
    "has nothing to press but Try again and the copy buttons (body %i, D-09)",
    async (_i, body) => {
      await drawn(body);
      for (const name of buttons()) {
        expect(name).toMatch(/^(Copy the .+|Try again: read how TierPlan was installed)$/);
      }
      expect(text()).not.toMatch(/\b(click|press) Update\b|Update now/i);
    },
  );
});

// The section as About has it: under one that reads the release on offer, with the hook of the tab.
function Page() {
  useSelfUpdateRefresh();
  useQuery(releasesQuery);
  return <InstallShape />;
}

// Draws the page and waits until both reads have answered.
async function opened(body: object = DOCKER_RUN) {
  installAnswer = () => Response.json(body);
  renderSection(Page);
  await screen.findByRole("heading", { name: "One-click update" });
  await act(() => settled(queryClient));
}

// The release on offer becomes what a check, a skip, an undo or the switch left behind.
async function told(over: Partial<typeof RELEASES>) {
  releases = { ...releases, ...over };
  await act(() => queryClient.refetchQueries({ queryKey: releasesQuery.queryKey }));
  await act(() => settled(queryClient));
}

// An answer the test gives when it chooses to.
function held() {
  let give: (response: Response) => void = () => {};
  const promise = new Promise<Response>((resolve) => {
    give = resolve;
  });
  return { answer: () => promise, give: (response: Response) => act(async () => give(response)) };
}

const heading = () => screen.getByRole("heading", { name: "How TierPlan was installed" });
const announced = () => section().querySelector('[role="status"][aria-live="polite"]')?.textContent;
const copyButton = (label: string) => screen.getByRole("button", { name: `Copy ${label}` });
const failing = () => Response.json({}, { status: 500 });
const LOAD_FAILED = "Couldn't load how TierPlan was installed.";

describe("How TierPlan was installed: a release that changes on the page (D-49)", () => {
  it("reads the install once for the first release answer", async () => {
    await opened();
    expect(reads).toEqual({ install: 1, releases: 1 });
  });

  it.each([
    ["the switch is turned off", { enabled: false, offer: null }],
    ["only the switch changes", { enabled: false }],
    ["a check finds a newer release", { offer: { version: "v0.6.0" } }],
    ["the offer goes away", { offer: null }],
    ["the version is skipped", { skip: SKIP }],
  ])("reads the install once again when %s", async (_what, over) => {
    await opened();
    installAnswer = () => Response.json(without("none_offered"));
    await told(over);
    await screen.findByText(NO_COMMAND[1][1]);
    expect(reads.install).toBe(2);
  });

  // Why there is no command hangs on more than the offer: a check can change the reason and leave the
  // offer as it was (WR-C1).
  it.each([
    [
      "the first check ends",
      { offer: null, lastCheckAt: undefined, lastOkAt: undefined },
      { lastCheckAt: CHECKED_AT, lastOkAt: CHECKED_AT },
    ],
    [
      "a first check fails",
      { offer: null, lastCheckAt: undefined, lastOkAt: undefined },
      { lastCheckAt: CHECKED_AT, lastErrorCode: "timed_out" },
    ],
    [
      "a check succeeds after none ever had",
      { offer: null, lastOkAt: undefined, lastErrorCode: "timed_out" },
      { lastOkAt: CHECKED_AT, lastErrorCode: "" },
    ],
    ["a check fails while up to date", { offer: null }, { lastErrorCode: "timed_out" }],
    [
      "a check succeeds after a failed one",
      { offer: null, lastErrorCode: "timed_out" },
      { lastErrorCode: "" },
    ],
    [
      "a newer release is held back",
      { offer: null },
      { blocked: { version: "v0.6.0", reason: "incomplete" } },
    ],
  ])("reads the install once again when %s", async (_what, before, over) => {
    releases = { ...RELEASES, ...before };
    await opened(without("none_offered"));
    await told(over);
    await waitFor(() => expect(reads.install).toBe(2));
    await act(() => settled(queryClient));
    expect(reads.install).toBe(2);
  });

  it("does not read it again when a check fails a second time", async () => {
    releases = { ...RELEASES, lastErrorCode: "timed_out" };
    await opened();
    await told({ lastErrorCode: "rate_limited", lastCheckAt: "2026-12-20T16:00:00Z" });
    expect(reads.releases).toBe(2);
    expect(reads.install).toBe(1);
  });

  it("reads it once again when the skip is undone", async () => {
    releases = { ...RELEASES, skip: SKIP };
    await opened(SKIPPED);
    await told({ skip: null });
    expect(reads.install).toBe(2);
  });

  it("does not read it again when only the check time changes", async () => {
    await opened();
    const later = "2026-12-20T16:00:00Z";
    await told({ lastCheckAt: later, lastOkAt: later, checking: true });
    expect(reads.releases).toBe(2);
    expect(reads.install).toBe(1);
  });

  it("asks again when the offer changes while the first read is still out", async () => {
    const first = held();
    installAnswer = first.answer;
    renderSection(Page);
    await waitFor(() => expect(reads).toEqual({ install: 1, releases: 1 }));
    await waitFor(() => expect(queryClient.getQueryData(releasesQuery.queryKey)).toBeTruthy());
    installAnswer = () => Response.json(without("up_to_date"));
    releases = { ...releases, offer: null };
    await act(() => queryClient.refetchQueries({ queryKey: releasesQuery.queryKey }));
    await screen.findByText(NO_COMMAND[0][1]);
    // The answer of the first read comes late and changes nothing.
    await first.give(Response.json(DOCKER_RUN));
    await act(() => settled(queryClient));
    expect(reads.install).toBe(2);
    expect(section().querySelector("pre")).toBeNull();
  });

  it("keeps the old steps while the read is out, and replaces all of it when that fails", async () => {
    await opened();
    const next = held();
    installAnswer = next.answer;
    releases = { ...releases, offer: { version: "v0.6.0" } };
    await act(() => queryClient.refetchQueries({ queryKey: releasesQuery.queryKey }));
    await waitFor(() => expect(reads.install).toBe(2));
    expect(stepItems()).toHaveLength(9);
    expect(announced()).toBe("");

    await next.give(failing());
    await screen.findByText(LOAD_FAILED);
    expect(section().querySelector("pre, ol, dl")).toBeNull();
    expect(text()).not.toContain("One-click update");
    expect(text()).not.toContain("TierPlan runs");
    expect(announced()).toBe("");
  });

  it("leaves the focus on a copy button whose step is still there", async () => {
    await opened();
    const button = copyButton("the pull command");
    button.focus();
    installAnswer = () => Response.json(SKIPPED);
    await told({ skip: SKIP });
    await screen.findByText("You skipped this version. The steps are here if you want it.");
    expect(document.activeElement).toBe(button);
    expect(announced()).toBe("");
  });

  it.each([
    ["a copy button whose step is gone", () => copyButton("the restart policy command"), NO_POLICY],
    ["a code block that is gone", () => section().querySelector("pre") as HTMLElement, UNMANAGED],
    ["a link that is gone", () => screen.getByRole("link", { name: /^Rolling back/ }), FRESH],
    ["a copy button when there is no command", () => copyButton("the pull command"), without("x")],
  ])("hands the focus of %s to the heading", async (_what, find, next) => {
    await opened();
    const element = find();
    element.focus();
    expect(document.activeElement).toBe(element);
    installAnswer = () => Response.json(next);
    await told({ offer: { version: "v0.6.0" } });
    await waitFor(() => expect(element.isConnected).toBe(false));
    expect(document.activeElement).toBe(heading());
    expect(announced()).toBe("");
  });

  it("hands it to the heading when the read fails and takes the content away", async () => {
    await opened();
    copyButton("the pull command").focus();
    installAnswer = failing;
    await told({ offer: { version: "v0.6.0" } });
    await screen.findByText(LOAD_FAILED);
    expect(document.activeElement).toBe(heading());
  });

  it("keeps track of the focus while the window is elsewhere", async () => {
    await opened();
    const button = copyButton("the restart policy command");
    button.focus();
    // What a browser sends when the window loses the focus: the element stays the active one.
    fireEvent.focusOut(button);
    installAnswer = () => Response.json(NO_POLICY);
    await told({ offer: { version: "v0.6.0" } });
    await waitFor(() => expect(button.isConnected).toBe(false));
    expect(document.activeElement).toBe(heading());
  });

  it("takes no focus from a person who had moved away", async () => {
    await opened();
    const button = copyButton("the restart policy command");
    button.focus();
    button.blur();
    installAnswer = () => Response.json(NO_POLICY);
    await told({ offer: { version: "v0.6.0" } });
    await waitFor(() => expect(button.isConnected).toBe(false));
    expect(document.activeElement).toBe(document.body);
  });

  it("does not read the install on a window focus, a reconnect or with time", async () => {
    vi.useFakeTimers();
    try {
      renderSection(Page);
      await waitUnderFakeClock(() => screen.getByRole("heading", { name: "One-click update" }));
      await act(async () => {
        focusManager.setFocused(false);
        focusManager.setFocused(true);
        window.dispatchEvent(new Event("visibilitychange"));
        window.dispatchEvent(new Event("focus"));
        onlineManager.setOnline(false);
        onlineManager.setOnline(true);
      });
      for (let minute = 0; minute < 10; minute += 1) {
        await act(() => vi.advanceTimersByTimeAsync(IDLE_POLL_MS));
      }
      // The release check was read all the while, and told nothing new.
      expect(reads.releases).toBeGreaterThan(5);
      expect(reads.install).toBe(1);
    } finally {
      focusManager.setFocused(undefined);
      cleanup();
      vi.useRealTimers();
    }
  });
});
