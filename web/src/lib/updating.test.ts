// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { api, suspendSessionReactions } from "@/api/client";
import { resetBasePathForTests } from "@/lib/base-path";
import { isPaused, onChangeRefused, reportAnswer, resetUpdatingForTests } from "@/lib/updating";

const HEADER = { "X-TierPlan-Updating": "1" };
const VERSION = { version: "v0.5.0", display: "v0.5.0 (abc1234)" };

const asked = (path: string, method = "GET") => ({
  method,
  url: window.location.origin + path,
});

const problem = (type: string, headers?: Record<string, string>) =>
  Response.json({ type, title: "Service Unavailable", status: 503 }, { status: 503, headers });

const held = () => reportAnswer(asked("/api/me"), Response.json({}, { headers: HEADER }));

beforeEach(() => {
  resetUpdatingForTests();
});

afterEach(() => {
  vi.unstubAllGlobals();
  for (const el of document.head.querySelectorAll('meta[name="tierplan-base"]')) el.remove();
  resetBasePathForTests();
});

describe("what begins the pause", () => {
  it("is nothing before an answer says so", async () => {
    await reportAnswer(asked("/api/me"), Response.json({}));
    expect(isPaused()).toBe(false);
  });

  it("is an answer with the header, whatever its status", async () => {
    await reportAnswer(asked("/api/me"), Response.json({}, { headers: HEADER }));
    expect(isPaused()).toBe(true);
  });

  it("is a 503 of type updating without the header", async () => {
    await reportAnswer(asked("/api/settings", "PUT"), problem("updating"));
    expect(isPaused()).toBe(true);
  });

  it("is not another 503, nor a proxy's own page", async () => {
    await reportAnswer(asked("/api/me"), problem("busy"));
    await reportAnswer(
      asked("/api/me"),
      new Response("<h1>Updating, try again</h1>", { status: 503 }),
    );
    expect(isPaused()).toBe(false);
  });

  it("is also learned while session reactions are suspended", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => Response.json({}, { headers: HEADER })),
    );
    const release = suspendSessionReactions();
    try {
      await api.GET("/api/me");
    } finally {
      release();
    }
    expect(isPaused()).toBe(true);
  });
});

describe("what ends the pause", () => {
  it("is only an answer of TierPlan to GET /api/version without the header", async () => {
    await held();
    await reportAnswer(asked("/api/me"), Response.json({}));
    expect(isPaused()).toBe(true);
    await reportAnswer(asked("/api/version"), Response.json(VERSION, { headers: HEADER }));
    expect(isPaused()).toBe(true);
    await reportAnswer(asked("/api/version"), new Response("Bad gateway", { status: 502 }));
    expect(isPaused()).toBe(true);
    await reportAnswer(asked("/api/version"), new Response("<h1>Maintenance</h1>"));
    expect(isPaused()).toBe(true);
    await reportAnswer(asked("/api/version"), Response.json(VERSION));
    expect(isPaused()).toBe(false);
  });

  it("is that answer under a base path too", async () => {
    const meta = document.createElement("meta");
    meta.name = "tierplan-base";
    meta.content = "/tp";
    document.head.append(meta);
    resetBasePathForTests();
    await held();
    await reportAnswer(asked("/tp/api/version"), Response.json(VERSION));
    expect(isPaused()).toBe(false);
  });
});

describe("a refused change", () => {
  it("is told to the listener, and a read or a held sign-in is not", async () => {
    const heard = vi.fn();
    const stop = onChangeRefused(heard);
    await reportAnswer(asked("/api/env/e1/stacks/s1/git/refs"), problem("updating"));
    await reportAnswer(asked("/api/auth/login", "POST"), problem("updating"));
    await reportAnswer(asked("/api/settings", "PUT"), Response.json({}, { headers: HEADER }));
    expect(heard).not.toHaveBeenCalled();
    await reportAnswer(asked("/api/settings", "PUT"), problem("updating"));
    expect(heard).toHaveBeenCalledTimes(1);
    stop();
    await reportAnswer(asked("/api/settings", "PUT"), problem("updating"));
    expect(heard).toHaveBeenCalledTimes(1);
  });
});
