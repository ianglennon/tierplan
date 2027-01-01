// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render } from "@testing-library/react";
import { type ComponentProps, createElement, type ReactNode } from "react";

import type { Rollout, RolloutRow, RolloutRun } from "@/api/rollout";
import { TooltipProvider } from "@/components/ui/tooltip";
import { ProgressPage } from "@/features/rollout/progress-page";
import { meQueryOptions } from "@/hooks/use-me";
import { makeMe } from "@/test-me";
import { TestRouter } from "@/test-router";

// What the tests of the progress page are built from: a run, its rows, a server that answers for both and the page
// itself, without the app around it.

export const FROM = "v0.5.0";
export const TO = "v0.5.1";

export const ADMIN = makeMe({ instanceAdmin: true });

export function runOf(over: Partial<RolloutRun> = {}): RolloutRun {
  return {
    id: "run-1",
    updateId: "up-1",
    state: "running",
    from: FROM,
    to: TO,
    startedBy: "ian",
    startedAt: "2026-12-31T08:00:00Z",
    endedAt: null,
    endedBy: null,
    stoppedAt: null,
    ...over,
  };
}

let rows = 0;

// A row of an agent that waits, unless the test says otherwise. Each has an ID of its own.
export function rowOf(over: Partial<RolloutRow> = {}): RolloutRow {
  rows += 1;
  return {
    id: `row-${rows}`,
    kind: "agent",
    environmentId: "env-1",
    environment: "Alpha",
    node: "node-1",
    state: "queued",
    reason: "",
    note: "",
    rollback: "",
    command: "",
    fromVersion: FROM,
    toVersion: TO,
    scanner: "",
    servesTierplan: false,
    ...over,
  };
}

export function rolloutOf(run: Partial<RolloutRun> | null, ...list: RolloutRow[]): Rollout {
  return { run: run === null ? null : runOf(run), rows: list };
}

// How the server fails to answer: a dropped connection, a proxy's 503 or a page of a proxy.
export type Down = "network" | "proxy" | "page";

export interface Server {
  calls: string[];
  down: Down | null;
  version: string;
  held: boolean;
  rollout: Rollout;
  // A status other than 200 for the read of the rollout alone.
  rolloutStatus: number;
  // What GET /api/settings/self-update says of the last update.
  last: object | null;
  // The bodies of the decisions about a stopped update that were sent, in their order.
  sent: { path: string; body: Record<string, unknown> }[];
  // The answer to each of them.
  decide: () => Response | Promise<Response>;
  fetch: (input: Request | string) => Promise<Response>;
}

export function server(rollout: Rollout): Server {
  const s: Server = {
    calls: [],
    down: null,
    version: TO,
    held: false,
    rollout,
    rolloutStatus: 200,
    last: null,
    sent: [],
    decide: () => new Response(null, { status: 204 }),
    fetch: async (input) => {
      const url = new URL(typeof input === "string" ? input : input.url, window.location.origin);
      const path = url.pathname;
      s.calls.push(path);
      if (s.down === "network") throw new TypeError("Failed to fetch");
      if (s.down === "proxy") return Response.json({ message: "no upstream" }, { status: 503 });
      if (s.down === "page") return new Response("<h1>Bad gateway</h1>", { status: 200 });
      const headers: Record<string, string> = s.held ? { "X-TierPlan-Updating": "true" } : {};
      const answer = (body: unknown, status = 200) => Response.json(body, { status, headers });
      if (typeof input !== "string" && input.method === "POST") {
        s.sent.push({ path, body: await input.clone().json() });
        return s.decide();
      }
      if (path === "/api/version") {
        return answer({
          version: s.version,
          display: `${s.version} (abc)`,
          commit: "abc",
          sourceUrl: "https://example.test",
          sourceTreeUrl: "https://example.test/tree",
        });
      }
      if (path === "/api/settings/self-update/rollout") {
        if (s.rolloutStatus === 200) return answer(s.rollout);
        return answer({ status: s.rolloutStatus, title: "no" }, s.rolloutStatus);
      }
      if (path === "/api/settings/self-update") {
        return answer({ button: "hidden", inProgress: null, download: null, last: s.last });
      }
      if (path === "/api/instance") {
        return answer({ instanceName: "Lab", needsSetup: false, rememberDays: 30 });
      }
      return answer({}, 404);
    },
  };
  return s;
}

export function reads(s: Server): number {
  return s.calls.filter((path) => path === "/api/settings/self-update/rollout").length;
}

// The page as the settings layout would hold it. beside is drawn next to it, for the banner.
export function renderPage({
  me = ADMIN,
  path = "/settings/about/update-progress",
  beside,
}: {
  me?: ReturnType<typeof makeMe>;
  path?: string;
  beside?: ReactNode;
} = {}) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false, refetchOnWindowFocus: false } },
  });
  client.setQueryData(meQueryOptions.queryKey, me);
  const view = render(
    createElement(
      QueryClientProvider,
      { client },
      createElement(
        TooltipProvider,
        null,
        // TestRouter's children are its required prop, which createElement takes as the argument after the props.
        createElement(
          TestRouter,
          { path } as ComponentProps<typeof TestRouter>,
          beside,
          createElement(ProgressPage),
        ),
      ),
    ),
  );
  return { client, ...view };
}
