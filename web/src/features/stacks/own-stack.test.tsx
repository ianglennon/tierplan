// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import {
  cleanup,
  fireEvent,
  render,
  renderHook,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { DeployRequestError, type StackDetail } from "@/api/stacks";
import { TooltipProvider } from "@/components/ui/tooltip";
import { RollbackAction } from "@/features/stack-deploy/deploy-result";
import { RestoreAction } from "@/features/stack-drift/restore-action";
import { HistoryPage } from "@/features/stack-history/history-page";
import { refusalKey } from "@/features/stacks/follow-operation";
import { GlobalStackList } from "@/features/stacks/global-stack-list";
import { ownStackNeeds, ownStackWords } from "@/features/stacks/own-stack";
import { RemoveStackDialog } from "@/features/stacks/remove-stack-dialog";
import { StackActions } from "@/features/stacks/stack-actions";
import { StackDetailLayout } from "@/features/stacks/stack-detail-layout";
import { StackList } from "@/features/stacks/stack-list";
import { StopStackDialog } from "@/features/stacks/stop-stack-dialog";
import { UpdateConfirmDialog } from "@/features/updates/update-confirm-dialog";
import { useT } from "@/i18n/use-t";
import "@/i18n";
import { makeMe } from "@/test-me";
import { TestRouter } from "@/test-router";
import { vulnSummary } from "@/test-vulns";

const toasts = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn(), info: vi.fn() }));
vi.mock("@/lib/toast", () => ({
  toastSuccess: toasts.success,
  toastError: toasts.error,
  toastInfo: toasts.info,
}));

const ENV = "e1";
const REASON = "TierPlan runs in this stack. Update it in Settings > About.";
const PROJECT_REASON = "TierPlan runs in this project. Update it in Settings > About.";
const REFUSED = "TierPlan runs in this stack, so it isn't changed from here. Nothing was changed.";
const NOTICE =
  "It isn't deployed, stopped or removed from here. To update TierPlan, open Settings > About. You can still edit the draft, compare it and read the logs.";
const MARK = "TierPlan (this instance)";

type Role = "viewer" | "operator" | "admin";
let role: Role;
let posts: string[];
// The stack the routes answer: its page and its row in the lists.
let detail: Record<string, unknown>;
let rows: Record<string, unknown>[];
let preview: Record<string, unknown>;
let client: QueryClient;

const row = (over: Record<string, unknown> = {}) => ({
  id: "s1",
  name: "tierplan",
  target: "swarm",
  source: "inline",
  managed: true,
  state: "running",
  lastDeployedAt: "2026-10-19T11:00:00Z",
  lastDeployedBy: "ada",
  hasDraft: false,
  ...over,
});

function stack(over: Partial<StackDetail> = {}): StackDetail {
  return {
    ...row(),
    envId: ENV,
    sourceRef: "",
    createdBy: "ada",
    createdAt: "2026-10-19T10:00:00Z",
    stopped: false,
    own: true,
    update: { state: "update_available", count: 2, notCheckable: [] },
    ...over,
  } as StackDetail;
}

const revision = (seq: number, over: Record<string, unknown> = {}) => ({
  seq,
  origin: "deploy",
  restoredFrom: 0,
  outcome: "good",
  createdBy: "ada",
  createdAt: "2026-10-20T10:00:00Z",
  failedService: "",
  code: "",
  reason: "",
  deployed: false,
  images: [],
  pinned: 0,
  adoptedFrom: "",
  ...over,
});

const refusal409 = () =>
  Response.json(
    { type: "own_stack", title: "Conflict", status: 409, detail: "the server's sentence" },
    { status: 409 },
  );

beforeEach(() => {
  role = "admin";
  posts = [];
  detail = stack() as unknown as Record<string, unknown>;
  rows = [row({ own: true }), row({ id: "s2", name: "shop" })];
  preview = { items: [], warnings: [], leftOut: [], offered: false, refusal: "own_service" };
  toasts.success.mockReset();
  toasts.error.mockReset();
  toasts.info.mockReset();
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  setCsrfToken("csrf");
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      if (path === "/api/me") return Response.json(makeMe({ envs: { [ENV]: role } }));
      if (path === "/api/environments") {
        return Response.json({ items: [{ id: ENV, name: "Prod", envType: "swarm" }] });
      }
      if (req.method === "POST" && /\/stacks\/s1\/(stop|start|remove|rollback)$/.test(path)) {
        posts.push(path);
        return refusal409();
      }
      if (req.method === "POST" && path === `/api/env/${ENV}/updates/run`) {
        posts.push(path);
        return Response.json({ jobId: "j1" }, { status: 202 });
      }
      if (path === `/api/env/${ENV}/updates/preview`) return Response.json(preview);
      if (path === `/api/env/${ENV}/stacks/s1`) return Response.json(detail);
      if (path === `/api/env/${ENV}/stacks/s1/services`) {
        return Response.json({
          items: [{ name: "tierplan_web", mode: "replicated", running: 1, desired: 1 }],
        });
      }
      if (path === `/api/env/${ENV}/stacks/s1/removal-preview`) {
        return Response.json({
          services: ["tierplan_web"],
          containers: [],
          networks: [],
          secrets: [],
          configs: [],
          volumes: [],
          externals: [],
          notReporting: [],
          hasDraft: false,
        });
      }
      if (path === `/api/env/${ENV}/stacks/s1/revisions`) {
        return Response.json({
          items: [revision(2, { deployed: true }), revision(1)],
          capped: false,
          kept: 20,
        });
      }
      const counts = { degraded: 0, stopped: 0, draft: 0, deployFailed: 0, drifted: 0 };
      if (path === `/api/env/${ENV}/stacks`) {
        return Response.json({
          items: rows,
          total: rows.length,
          unfilteredTotal: rows.length,
          capped: false,
          statusCounts: { ...counts, behind: 0, syncError: 0 },
        });
      }
      if (path === "/api/stacks") {
        return Response.json({
          groups: [{ envId: ENV, envName: "Prod", target: "swarm", stacks: rows }],
          failedEnvironments: [],
          total: rows.length,
          unfilteredTotal: rows.length,
          capped: false,
          statusCounts: counts,
        });
      }
      if (path === `/api/env/${ENV}/vulns/summary`) return Response.json(vulnSummary());
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  client.clear();
});

function mount(node: ReactNode) {
  return render(
    <QueryClientProvider client={client}>
      <TestRouter>
        <TooltipProvider>{node}</TooltipProvider>
      </TestRouter>
    </QueryClientProvider>,
  );
}

const describedBy = (el: HTMLElement) =>
  (el.getAttribute("aria-describedby") ?? "")
    .split(" ")
    .map((id) => document.getElementById(id)?.textContent ?? "")
    .join(" ")
    .trim();

// The control is off and says why: it is aria-disabled, its description is the reason, and pressing it only says it.
function expectOff(el: HTMLElement, reason = REASON) {
  expect(el.getAttribute("aria-disabled")).toBe("true");
  expect(describedBy(el)).toContain(reason);
  toasts.info.mockReset();
  fireEvent.click(el);
  expect(toasts.info).toHaveBeenCalledWith(reason);
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(screen.queryByRole("alertdialog")).toBeNull();
}

async function openMenu(name: string) {
  const trigger = await screen.findByRole("button", { name });
  fireEvent.pointerDown(trigger, { button: 0, ctrlKey: false });
}

const HEADER = ["Update stack (2)", "Update images…", "Stop stack…"] as const;

describe("the words for TierPlan's own stack", () => {
  const translator = () => renderHook(() => useT()).result.current;

  it("says nothing about a stack that is not TierPlan's own", () => {
    const t = translator();
    expect(ownStackNeeds(t, stack({ own: false }))).toBeUndefined();
    expect(ownStackNeeds(t, stack({ own: undefined }))).toBeUndefined();
    expect(ownStackNeeds(t, undefined)).toBeUndefined();
  });

  it("says stack on a swarm and project on a standalone host", () => {
    const t = translator();
    expect(ownStackNeeds(t, stack())).toEqual({ allowed: false, reason: REASON });
    expect(ownStackNeeds(t, stack({ target: "standalone" }))).toEqual({
      allowed: false,
      reason: PROJECT_REASON,
    });
  });

  it("words the server's refusal own_stack", () => {
    const t = translator();
    const err = new DeployRequestError(409, "own_stack", [], "the server's sentence");
    expect(t(refusalKey(err), ownStackWords(stack()))).toBe(REFUSED);
    expect(t(refusalKey(err), ownStackWords(stack({ target: "standalone" })))).toBe(
      "TierPlan runs in this project, so it isn't changed from here. Nothing was changed.",
    );
  });
});

describe("the header of TierPlan's own stack", () => {
  it.each<Role>(["viewer", "operator", "admin"])(
    "offers no change to %s, with the one reason",
    async (who) => {
      role = who;
      mount(<StackActions stack={stack()} />);

      for (const name of HEADER) {
        const button = await screen.findByRole("button", { name });
        await waitFor(() => expectOff(button));
      }
      await openMenu("More actions for tierplan");
      expectOff(await screen.findByRole("menuitem", { name: "Remove…" }));
      expect(posts).toEqual([]);
    },
  );

  it("keeps Start stack off for a stopped stack", async () => {
    mount(<StackActions stack={stack({ state: "stopped" })} />);
    expectOff(await screen.findByRole("button", { name: "Start stack" }));
    expect(posts).toEqual([]);
  });

  it("says project for a compose project", async () => {
    mount(<StackActions stack={stack({ target: "standalone" })} />);
    for (const name of HEADER) {
      expectOff(await screen.findByRole("button", { name }), PROJECT_REASON);
    }
  });

  it("leaves Copy stack name and Scan now working", async () => {
    mount(<StackActions stack={stack()} />);
    await openMenu("More actions for tierplan");
    for (const name of ["Copy stack name", "Scan now"]) {
      const item = await screen.findByRole("menuitem", { name });
      expect(item.getAttribute("aria-disabled")).not.toBe("true");
    }
  });

  it("leaves the actions of any other stack as they were", async () => {
    role = "operator";
    mount(<StackActions stack={stack({ name: "shop", own: undefined })} />);
    await screen.findByRole("button", { name: "Stop stack…" });

    const actions = screen
      .getAllByRole("button")
      .map((b) => [b.textContent, b.getAttribute("aria-disabled") ?? "on"]);
    expect(actions).toEqual([
      ["Update stack (2)", "on"],
      ["Update images…", "on"],
      ["Stop stack…", "on"],
      ["More", "on"],
    ]);
  });
});

describe("TierPlan's own stack in the lists", () => {
  const lists: [string, () => ReactNode][] = [
    [
      "the environment's list",
      () => (
        <StackList
          envId={ENV}
          creating={false}
          onCreatingChange={() => {}}
          search={{}}
          onSearchChange={() => {}}
        />
      ),
    ],
    [
      "the list of every environment",
      () => (
        <GlobalStackList
          creating={false}
          onCreatingChange={() => {}}
          search={{}}
          onSearchChange={() => {}}
        />
      ),
    ],
  ];

  it.each(lists)("is marked in %s, once, and no other row is", async (_name, list) => {
    mount(list());
    const link = await screen.findByRole("link", { name: "tierplan" });
    const own = link.closest("tr") as HTMLElement;
    expect(within(own).getByText(MARK)).toBeTruthy();
    expect(screen.getAllByText(MARK)).toHaveLength(1);
  });

  it.each<Role>(["viewer", "operator", "admin"])(
    "offers no change in its row menu to %s",
    async (who) => {
      role = who;
      mount(lists[0]?.[1]());
      await openMenu("Actions for tierplan");

      const open = await screen.findByRole("menuitem", { name: "Open stack" });
      expect(open.getAttribute("aria-disabled")).not.toBe("true");
      for (const name of ["Update images…", "Stop stack…", "Remove…"]) {
        await waitFor(() => expectOff(screen.getByRole("menuitem", { name })));
      }
      expect(posts).toEqual([]);
    },
  );

  it("keeps Start stack off in the row menu of a stopped stack", async () => {
    rows = [row({ own: true, state: "stopped" })];
    mount(lists[0]?.[1]());
    await openMenu("Actions for tierplan");
    expectOff(await screen.findByRole("menuitem", { name: "Start stack" }));
    expect(posts).toEqual([]);
  });
});

describe("the page of TierPlan's own stack", () => {
  const page = () => (
    <StackDetailLayout envId={ENV} stackId="s1">
      <p>The tab</p>
    </StackDetailLayout>
  );

  it("carries the mark and says once, above the tabs, why nothing is changed here", async () => {
    mount(page());
    const notice = await screen.findByText(NOTICE, { exact: false });
    expect(screen.getAllByText(NOTICE, { exact: false })).toHaveLength(1);
    expect(screen.getByText("TierPlan runs in this stack")).toBeTruthy();
    expect(screen.getByRole("link", { name: "Open About" }).getAttribute("href")).toBe(
      "/settings/about",
    );
    expect(screen.getByText(MARK)).toBeTruthy();
    const tabs = screen.getByRole("tablist");
    expect(notice.compareDocumentPosition(tabs) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(within(tabs).getByRole("tab", { name: "Editor" })).toBeTruthy();
  });

  it("keeps Start stack of the stopped alert off", async () => {
    detail = stack({ state: "stopped", stopped: true }) as unknown as Record<string, unknown>;
    mount(page());
    await screen.findByText("tierplan is stopped");
    const alert = document.querySelector("[data-slot=stopped-alert]") as HTMLElement;
    expectOff(within(alert).getByRole("button", { name: "Start stack" }));
    expect(posts).toEqual([]);
  });

  it("says nothing of the kind on any other stack's page", async () => {
    detail = stack({ own: undefined }) as unknown as Record<string, unknown>;
    mount(page());
    await screen.findByRole("heading", { name: "tierplan", level: 2 });
    expect(screen.queryByText(NOTICE, { exact: false })).toBeNull();
    expect(screen.queryByText(MARK)).toBeNull();
  });
});

describe("the server refuses all the same", () => {
  const other = () => stack({ name: "shop", own: undefined });

  it("words a refused removal in the dialog", async () => {
    mount(<RemoveStackDialog stack={other()} open onOpenChange={() => {}} />);
    await screen.findByText("tierplan_web");
    fireEvent.change(screen.getByRole("textbox"), { target: { value: "shop" } });
    fireEvent.click(screen.getByRole("button", { name: "Remove stack" }));
    expect((await screen.findByRole("alert")).textContent).toContain(REFUSED);
  });

  it("words a refused stop in the dialog", async () => {
    mount(<StopStackDialog stack={other()} open onOpenChange={() => {}} />);
    fireEvent.click(await screen.findByRole("button", { name: "Stop stack" }));
    expect((await screen.findByRole("alert")).textContent).toContain(REFUSED);
  });

  it("words a refused start in a toast", async () => {
    mount(<StackActions stack={stack({ name: "shop", own: undefined, state: "stopped" })} />);
    fireEvent.click(await screen.findByRole("button", { name: "Start stack" }));
    await waitFor(() =>
      expect(toasts.error).toHaveBeenCalledWith(expect.stringContaining(REFUSED)),
    );
  });
});

describe("the confirm of an update the server does not offer", () => {
  it("is titled for TierPlan and not as nothing to update", async () => {
    mount(
      <UpdateConfirmDialog
        envId={ENV}
        envName="Prod"
        workload={{ kind: "stack", name: "tierplan" }}
        onClose={() => {}}
      />,
    );
    expect(await screen.findByText("TierPlan isn't updated from here")).toBeTruthy();
    expect(screen.queryByText("Nothing to update")).toBeNull();
    expect(
      screen.getByText(
        "TierPlan runs in this service or in its stack. Update TierPlan in Settings > About.",
      ),
    ).toBeTruthy();
  });
});

describe("the history and drift of TierPlan's own stack", () => {
  it.each<Role>(["viewer", "operator", "admin"])(
    "keeps the roll back off for %s, in the card and the row menu",
    async (who) => {
      role = who;
      mount(<HistoryPage envId={ENV} stackId="s1" rev={1} />);

      // Asked for again each time: the control is drawn anew once the stack's page says whose it is.
      const name = "Roll back to revision #1";
      await screen.findByRole("button", { name });
      await waitFor(() => expectOff(screen.getByRole("button", { name })));
      await openMenu("Actions for revision #1");
      expectOff(await screen.findByRole("menuitem", { name: "Roll back to revision #1…" }));
      expect(screen.queryByRole("link", { name: /Roll back to revision/ })).toBeNull();
    },
  );

  it("keeps Redeploy to restore off", async () => {
    mount(<RestoreAction envId={ENV} stackId="s1" drifted variant="default" />);
    const name = "Redeploy to restore";
    await waitFor(() => expectOff(screen.getByRole("button", { name })));
  });

  it("keeps the roll back after a failed deploy off", async () => {
    mount(<RollbackAction envId={ENV} stackId="s1" retry={false} revision={1} />);
    const name = "Roll back to previous version";
    await waitFor(() => expectOff(screen.getByRole("button", { name })));
    expect(posts).toEqual([]);
  });

  it("words a roll back the server refused all the same", async () => {
    detail = stack({ own: undefined }) as unknown as Record<string, unknown>;
    mount(<RollbackAction envId={ENV} stackId="s1" retry={false} revision={1} />);
    const button = await screen.findByRole("button", { name: "Roll back to previous version" });
    await waitFor(() => expect(button.getAttribute("aria-disabled")).toBeNull());
    fireEvent.click(button);
    await waitFor(() => expect(toasts.error).toHaveBeenCalledWith(REFUSED));
  });
});
