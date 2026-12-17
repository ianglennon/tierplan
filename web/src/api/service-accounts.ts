// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { queryOptions } from "@tanstack/react-query";

import { api } from "@/api/client";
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
