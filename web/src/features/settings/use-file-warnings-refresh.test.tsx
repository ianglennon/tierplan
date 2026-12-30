// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider, useQuery } from "@tanstack/react-query";
import { act, cleanup, render, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { installQuery } from "@/api/selfupdate";
import { WARNINGS_KEY } from "@/api/warnings";
import { useFileWarningsRefresh } from "@/features/settings/use-file-warnings-refresh";
import { settled } from "@/test-settle";

// The bell's file entry and the file section of About must agree, so the warnings are read again
// when the section's state changes.

let client: QueryClient;
let installs: number;
let warnings: number;
let fileImage: { state: string; image: string } | null;
let installFails: boolean;

const serve = async () => {
  installs += 1;
  return installFails ? Response.json({}, { status: 500 }) : Response.json({ fileImage });
};

beforeEach(() => {
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  installs = 0;
  warnings = 0;
  installFails = false;
  fileImage = { state: "older", image: "x:0.4" };
  vi.stubGlobal("fetch", vi.fn(serve));
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  client.clear();
});

// The bell, which reads the warnings.
function Bell() {
  useQuery({
    queryKey: WARNINGS_KEY,
    queryFn: async () => {
      warnings += 1;
      return warnings;
    },
  });
  return null;
}

function Watcher() {
  useFileWarningsRefresh();
  return null;
}

// The section, which reads the install.
function Section() {
  useQuery(installQuery);
  return null;
}

async function open() {
  render(
    <QueryClientProvider client={client}>
      <Bell />
      <Watcher />
      <Section />
    </QueryClientProvider>,
  );
  await waitFor(() => expect(installs).toBe(1));
  await act(() => settled(client));
}

const reread = async () => {
  await act(() => client.refetchQueries({ queryKey: installQuery.queryKey }));
  await act(() => settled(client));
};

describe("useFileWarningsRefresh", () => {
  it("does not take the first answer as a change", async () => {
    await open();
    expect(warnings).toBe(1);
  });

  it("reads the warnings again once for each change of the state", async () => {
    await open();
    fileImage = { state: "matches", image: "x:0.5" };
    await reread();
    expect(warnings).toBe(2);
    await reread();
    expect(warnings).toBe(2);
    fileImage = null;
    await reread();
    expect(warnings).toBe(3);
    fileImage = { state: "older", image: "x:0.4" };
    await reread();
    expect(warnings).toBe(4);
  });

  it("reads nothing for another reference with the same state", async () => {
    await open();
    fileImage = { state: "older", image: "x:0.3" };
    await reread();
    expect(warnings).toBe(1);
  });

  it("reads nothing for a failed read of the install", async () => {
    await open();
    installFails = true;
    await reread();
    expect(warnings).toBe(1);
  });

  it("asks for the install itself at no time, and keeps no answer", async () => {
    render(
      <QueryClientProvider client={client}>
        <Watcher />
      </QueryClientProvider>,
    );
    await act(() => settled(client));
    expect(installs).toBe(0);
    expect(client.getQueryCache().find({ queryKey: installQuery.queryKey })?.gcTime).toBe(0);
  });
});
