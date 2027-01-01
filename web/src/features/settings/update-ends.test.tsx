// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { useState } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import { type Rollout, rolloutQuery } from "@/api/rollout";
import { TooltipProvider } from "@/components/ui/tooltip";
import { useWarnings } from "@/components/warnings";
import { JobsIndicator } from "@/features/jobs/jobs-indicator";
import { ADMIN, rolloutOf, rowOf, TO } from "@/features/rollout/fixtures";
import { ProgressPage } from "@/features/rollout/progress-page";
import { LastUpdate } from "@/features/settings/last-update";
import { TierPlanUpdates } from "@/features/settings/tierplan-updates";
import { resetUpdatingForTests } from "@/lib/updating";
import "@/i18n";
import { TestRouter } from "@/test-router";
import { settled } from "@/test-settle";

// About and the bell while an update of the proxies and agents ends or stops (FLEET-02, FLEET-03; D-33, D-45). The jobs
// indicator of the header is what learns of it on every page, so the tests draw it beside them.

const NEWER = "v0.6.0";
const STILL =
  "TierPlan is still updating proxies and agents. You can update again when that has finished.";

let rollout: Rollout;
let warnings: string[];

beforeEach(() => {
  rollout = rolloutOf({ state: "running" }, rowOf({ state: "updating" }));
  warnings = [];
  setCsrfToken("csrf");
  resetUpdatingForTests();
  queryClient.setDefaultOptions({ queries: { retry: false, refetchOnWindowFocus: false } });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: Request | string) => {
      const url = typeof input === "string" ? input : input.url;
      switch (new URL(url, window.location.origin).pathname) {
        case "/api/me":
          return Response.json(ADMIN);
        case "/api/settings/self-update/rollout":
          return Response.json(rollout);
        case "/api/settings/self-update":
          return Response.json({
            button: "show",
            inProgress: null,
            download: null,
            last: { updateId: "up-1", outcome: "updated", from: "v0.5.0", to: TO, service: false },
            progress: { state: rollout.run?.state, hasRows: true, to: TO },
          });
        case "/api/settings/releases":
          return Response.json({
            enabled: true,
            storedEnabled: true,
            locked: false,
            running: TO,
            unavailableReason: "",
            offer: { version: NEWER },
            skip: null,
            lastCheckAt: "2026-12-31T07:00:00Z",
            lastOkAt: "2026-12-31T07:00:00Z",
            blocked: null,
            lastErrorCode: "",
            checking: false,
          });
        case "/api/warnings":
          return Response.json({ items: warnings.map((id) => ({ id })) });
        default:
          return Response.json({}, { status: 404 });
      }
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  queryClient.clear();
  setCsrfToken(null);
  resetUpdatingForTests();
});

// What the bell has.
function Bell() {
  const { items } = useWarnings();
  return <output data-testid="bell">{items.map((item) => item.id).join(" ")}</output>;
}

function App() {
  const [page, setPage] = useState<"about" | "progress">("about");
  return (
    <>
      <JobsIndicator />
      <Bell />
      <button type="button" onClick={() => setPage(page === "about" ? "progress" : "about")}>
        other page
      </button>
      {page === "about" ? (
        <>
          <TierPlanUpdates />
          <LastUpdate />
        </>
      ) : (
        <ProgressPage />
      )}
    </>
  );
}

const quiet = () => act(() => settled(queryClient));

function draw() {
  render(
    <QueryClientProvider client={queryClient}>
      <TooltipProvider>
        <TestRouter path="/settings/about">
          <App />
        </TestRouter>
      </TooltipProvider>
    </QueryClientProvider>,
  );
}

async function shows() {
  draw();
  await screen.findByRole("button", { name: /^Jobs/ });
  await quiet();
}

const turn = async () => {
  fireEvent.click(screen.getByRole("button", { name: "other page" }));
  await quiet();
};

// The next read of the update, whoever makes it.
async function moves(state: string, row: Parameters<typeof rowOf>[0], ...ids: string[]) {
  rollout = rolloutOf(
    { state, endedAt: state === "halted" ? null : "2026-12-31T09:00:00Z" },
    rowOf(row),
  );
  warnings = ids;
  await act(() => queryClient.refetchQueries({ queryKey: rolloutQuery.queryKey, exact: true }));
  await quiet();
}

const updates = () => within(screen.getByRole("region", { name: "TierPlan updates" }));
const UPDATE = { name: `Update to ${NEWER}` };
const updateButton = () => updates().queryByRole("button", UPDATE);
const stillLine = () => updates().queryByText(STILL, { exact: false });
const bell = () => screen.getByTestId("bell").textContent;

const ENDS: [string, Parameters<typeof rowOf>[0], string, string][] = [
  ["done", { state: "done" }, "rollout_finished", "Proxies and agents were updated too."],
  [
    "halted",
    { state: "failed", reason: "not_started", rollback: "done" },
    "rollout_stopped",
    "The update stopped on a proxy or agent. It's waiting for you.",
  ],
  [
    "ended",
    { state: "queued" },
    "rollout_ended",
    "The update of proxies and agents was ended before it finished.",
  ],
];

describe("an update of the proxies and agents that goes from running", () => {
  it.each(ENDS)("to %s gives About its button back", async (state, row, id, line) => {
    await shows();
    expect(updateButton()).toBeNull();
    expect(stillLine()).toBeTruthy();
    await moves(state, row, id);
    expect(await screen.findByText(line)).toBeTruthy();
    expect(await updates().findByRole("button", UPDATE)).toBeTruthy();
    expect(stillLine()).toBeNull();
    await waitFor(() => expect(bell()).toBe(id));
  });

  it.each(ENDS)("to %s on the progress page is known to About afterwards", async (state, row) => {
    await shows();
    await turn();
    await moves(state, row);
    await turn();
    expect(await updates().findByRole("button", UPDATE)).toBeTruthy();
    expect(stillLine()).toBeNull();
  });

  it("is known to About also where the first update is seen while it is open", async () => {
    const running = rollout;
    rollout = rolloutOf(null);
    draw();
    expect(await updates().findByRole("button", UPDATE)).toBeTruthy();
    await quiet();
    rollout = running;
    await act(() => queryClient.refetchQueries({ queryKey: rolloutQuery.queryKey, exact: true }));
    await waitFor(() => expect(stillLine()).toBeTruthy());
    expect(updateButton()).toBeNull();
  });

  it("asks for nothing more while its state stays", async () => {
    await shows();
    const states = () =>
      vi
        .mocked(fetch)
        .mock.calls.filter(([input]) =>
          /\/api\/(settings\/self-update|warnings)$/.test((input as Request).url),
        ).length;
    const before = states();
    await moves("running", { state: "verifying" });
    expect(states()).toBe(before);
  });
});
