// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { queryOptions } from "@tanstack/react-query";

import { api } from "@/api/client";
import { readProblem } from "@/api/problem";
import type { components } from "@/api/schema";

export type ServiceAccount = components["schemas"]["ServiceAccountBody"];
export type ServiceAccountDetail = components["schemas"]["ServiceAccountDetailBody"];

// The ["service-accounts"] query: every live service account, sorted by name.
// Like the user list it is read whole, searched in the browser and never paged.
export const serviceAccountsQuery = queryOptions({
  queryKey: ["service-accounts"],
  queryFn: async (): Promise<ServiceAccount[]> => {
    const { data } = await api.GET("/api/service-accounts");
    if (!data) throw new Error("GET /api/service-accounts failed");
    return data.items ?? [];
  },
});

// ServiceAccountNotFoundError is the 404 of GET /api/service-accounts/{id}: an
// unknown or deleted account, or the ID of a person. The page shows the P1
// "Page not found" page for it.
export class ServiceAccountNotFoundError extends Error {
  constructor() {
    super("service account not found");
    this.name = "ServiceAccountNotFoundError";
  }
}

// The ["service-accounts", id] query: one account for its page. It sits under
// the ["service-accounts"] key, so refreshing the list refreshes the page too. A
// 404 is not retried.
export const serviceAccountQuery = (id: string) =>
  queryOptions({
    queryKey: ["service-accounts", id],
    queryFn: async (): Promise<ServiceAccountDetail> => {
      const { data, response } = await api.GET("/api/service-accounts/{id}", {
        params: { path: { id } },
      });
      if (!data) {
        if (response.status === 404) throw new ServiceAccountNotFoundError();
        throw new Error("GET /api/service-accounts/{id} failed");
      }
      return data;
    },
    retry: (count, error) => !(error instanceof ServiceAccountNotFoundError) && count < 1,
  });

export interface NewServiceAccount {
  name: string;
  description: string;
}

export type CreateServiceAccountResult =
  | { kind: "ok"; account: ServiceAccount }
  // 409 username_taken: the name is in use, by a person or another service account.
  | { kind: "taken" }
  // 409 username_reserved: the name belonged to a deleted account.
  | { kind: "reserved" }
  // 422 on body.name. descriptionTooLong is also true when body.description was refused in the
  // same answer, so the dialog can mark both fields at once.
  | { kind: "invalid"; descriptionTooLong: boolean }
  // 422 on body.description alone.
  | { kind: "descriptionTooLong" }
  | { kind: "rateLimited" }
  | { kind: "error" }
  // The request never got an answer: the network or the server is down.
  | { kind: "unreachable" };

// createServiceAccount adds a service account. The answer carries no link and no token: a service
// account cannot sign in and has no password.
export async function createServiceAccount(
  input: NewServiceAccount,
): Promise<CreateServiceAccountResult> {
  try {
    const { data, error, response } = await api.POST("/api/service-accounts", {
      body: { name: input.name, description: input.description || undefined },
    });
    if (data) return { kind: "ok", account: data };
    const problem = readProblem(error, response);
    if (problem.status === 409 && problem.type === "username_taken") return { kind: "taken" };
    if (problem.status === 409 && problem.type === "username_reserved") {
      return { kind: "reserved" };
    }
    if (problem.status === 422) {
      const name = problem.fields.some((f) => f.location === "body.name");
      const description = problem.fields.some((f) => f.location === "body.description");
      if (name) return { kind: "invalid", descriptionTooLong: description };
      if (description) return { kind: "descriptionTooLong" };
    }
    if (problem.status === 429) return { kind: "rateLimited" };
    return { kind: "error" };
  } catch {
    return { kind: "unreachable" };
  }
}

// What a change to an existing account answers. A save based on an old version of the account is
// stale (409 stale_change); an account that is gone, or that is a person, is 404.
export type ServiceAccountChangeResult =
  | { kind: "ok"; account: ServiceAccountDetail }
  | { kind: "stale" }
  | { kind: "gone" }
  | { kind: "descriptionTooLong" }
  | { kind: "error" };

function changeFailure(error: unknown, response: { status: number }): ServiceAccountChangeResult {
  const problem = readProblem(error, response);
  if (problem.status === 409 && problem.type === "stale_change") return { kind: "stale" };
  if (problem.status === 404) return { kind: "gone" };
  if (problem.status === 422 && problem.fields.some((f) => f.location === "body.description")) {
    return { kind: "descriptionTooLong" };
  }
  return { kind: "error" };
}

// updateServiceAccount saves the description, the one thing about an account that can change. If
// the account changed since updatedAt was read, nothing is saved and the result is stale.
export async function updateServiceAccount(
  id: string,
  change: { description: string; updatedAt: string },
): Promise<ServiceAccountChangeResult> {
  try {
    const { data, error, response } = await api.PATCH("/api/service-accounts/{id}", {
      params: { path: { id } },
      body: change,
    });
    return data ? { kind: "ok", account: data } : changeFailure(error, response);
  } catch {
    return { kind: "error" };
  }
}

// disableServiceAccount makes every token of the account refuse; its roles and teams are kept.
export async function disableServiceAccount(id: string): Promise<ServiceAccountChangeResult> {
  try {
    const { data, error, response } = await api.POST("/api/service-accounts/{id}/disable", {
      params: { path: { id } },
    });
    return data ? { kind: "ok", account: data } : changeFailure(error, response);
  } catch {
    return { kind: "error" };
  }
}

// enableServiceAccount lets the tokens of a disabled account work again.
export async function enableServiceAccount(id: string): Promise<ServiceAccountChangeResult> {
  try {
    const { data, error, response } = await api.POST("/api/service-accounts/{id}/enable", {
      params: { path: { id } },
    });
    return data ? { kind: "ok", account: data } : changeFailure(error, response);
  } catch {
    return { kind: "error" };
  }
}

export type DeleteServiceAccountResult = { kind: "ok" } | { kind: "gone" } | { kind: "error" };

// deleteServiceAccount turns a service account into a tombstone and revokes its tokens. It cannot
// be undone, and its name stays reserved. The answer carries no account: there is nothing left to
// show.
export async function deleteServiceAccount(id: string): Promise<DeleteServiceAccountResult> {
  try {
    const { error, response } = await api.DELETE("/api/service-accounts/{id}", {
      params: { path: { id } },
    });
    if (response.ok) return { kind: "ok" };
    return readProblem(error, response).status === 404 ? { kind: "gone" } : { kind: "error" };
  } catch {
    return { kind: "error" };
  }
}
