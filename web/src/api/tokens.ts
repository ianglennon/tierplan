// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { infiniteQueryOptions, keepPreviousData, queryOptions } from "@tanstack/react-query";

import { api } from "@/api/client";
import { readProblem } from "@/api/problem";
import type { components } from "@/api/schema";
import { type AdminTokensSearch, adminTokensParams } from "@/features/access/admin-tokens-search";

export type TokenInfo = components["schemas"]["TokenBody"];
export type TokenList = components["schemas"]["TokensBody"];
export type CreateTokenInput = components["schemas"]["CreateTokenBody"];
export type APITokenSettings = components["schemas"]["APITokenSettingsBody"];
// One token of the admin list, with its owner, and one page of that list.
export type AdminToken = components["schemas"]["AdminTokenBody"];
export type AdminTokenList = components["schemas"]["AdminTokensBody"];

// The ["tokens", "mine"] query: the signed-in user's live API tokens, newest
// first, and whether API tokens are switched on for the instance.
export const myTokensQuery = queryOptions({
  queryKey: ["tokens", "mine"],
  queryFn: async () => {
    const { data } = await api.GET("/api/me/tokens");
    if (!data) throw new Error("GET /api/me/tokens failed");
    return data;
  },
});

// The ["tokens", "admin", ...] query: every token on the server for an instance admin, newest first,
// 50 to a page, narrowed on the server by the filters. The key holds the filters and nothing else,
// so one view is one cache entry. A filter change keeps the rows of the old filters on screen until
// the first page of the new ones is there. A page that fails shows the inline error with Retry, so
// there is no automatic retry.
export function adminTokensQuery(search: AdminTokensSearch) {
  const params = adminTokensParams(search);
  return infiniteQueryOptions({
    queryKey: ["tokens", "admin", params.status ?? null, params.kind ?? null, params.q ?? null],
    initialPageParam: undefined as string | undefined,
    queryFn: async ({ pageParam }) => {
      const { data } = await api.GET("/api/tokens", {
        params: { query: { ...params, cursor: pageParam } },
      });
      if (!data) throw new Error("GET /api/tokens failed");
      return data;
    },
    getNextPageParam: (last) => last.nextCursor ?? undefined,
    placeholderData: keepPreviousData,
    retry: false,
  });
}

export type CreateTokenResult =
  // The secret is in this one response only; the caller keeps it in component
  // state and nowhere else.
  | { kind: "ok"; token: TokenInfo; secret: string }
  | { kind: "nameTaken" }
  // The owner already holds the most live tokens allowed.
  | { kind: "limit"; count?: number }
  | { kind: "disabled" }
  // A read-write token needs the owner's password again, and this one was wrong or empty.
  | { kind: "wrongPassword" }
  // Too many password attempts for now.
  | { kind: "rateLimited" }
  // Write tokens are switched off for the instance, so a write token cannot be made.
  | { kind: "writesDisabled" }
  // One of the chosen environments is not one the caller can see now. The server never says which.
  | { kind: "envNotFound" }
  // A service account's token source only: the account is disabled (409 service_account_disabled),
  // so it can make no token. createMyToken never returns this.
  | { kind: "accountDisabled" }
  // A service account's token source only: the account is gone (404 service_account_not_found).
  // createMyToken never returns this.
  | { kind: "accountGone" }
  | { kind: "invalid" }
  | { kind: "error" }
  // The request itself failed: no answer reached us.
  | { kind: "unreachable" };

// limitCount reads the live-token count out of the server's sentence, "You have
// 50 tokens. ...", so the message can name it. Absent when it cannot be read.
function limitCount(detail: string | undefined): number | undefined {
  const match = detail ? /(\d+)/.exec(detail) : null;
  return match?.[1] ? Number(match[1]) : undefined;
}

// createMyToken makes one token for the caller: read-only, or read and write with the caller's
// password in the same request.
export async function createMyToken(body: CreateTokenInput): Promise<CreateTokenResult> {
  try {
    const { data, error, response } = await api.POST("/api/me/tokens", { body });
    if (data) return { kind: "ok", token: data.token, secret: data.secret };
    const problem = readProblem(error, response);
    if (problem.status === 409) {
      if (problem.type === "token_name_taken") return { kind: "nameTaken" };
      if (problem.type === "token_limit") {
        return { kind: "limit", count: limitCount(problem.detail) };
      }
      if (problem.type === "api_tokens_disabled") return { kind: "disabled" };
      if (problem.type === "api_writes_disabled") return { kind: "writesDisabled" };
    }
    if (problem.status === 429) return { kind: "rateLimited" };
    if (problem.status === 422) {
      const wrong = problem.fields.some(
        (f) => f.location === "body.currentPassword" && f.message === "current_password_incorrect",
      );
      if (wrong) return { kind: "wrongPassword" };
      const missing = problem.fields.some(
        (f) => f.location === "body.envIds" && f.message === "env_not_found",
      );
      return missing ? { kind: "envNotFound" } : { kind: "invalid" };
    }
    return { kind: "error" };
  } catch {
    return { kind: "unreachable" };
  }
}

// The rotate form always states an expiry: a date, or null for "never expires". The API also accepts
// a body that leaves expiresAt out and keeps the token's current expiry, but the form never relies on
// that, so this type requires the field the generated one leaves optional.
export type RotateTokenInput = Omit<components["schemas"]["RotateMyTokenBody"], "expiresAt"> & {
  expiresAt: string | null;
};

export type RotateTokenResult =
  // The new secret is in this one response only; the caller keeps it in component state and
  // nowhere else. previousUntil is when the old secret stops, absent when it stopped at once.
  | { kind: "ok"; token: TokenInfo; secret: string; previousUntil?: string }
  // The token is gone: revoked, or never the caller's.
  | { kind: "notFound" }
  // Write tokens are switched off for the instance, so a read-and-write token cannot be rotated.
  | { kind: "writesDisabled" }
  // API tokens are switched off for the instance.
  | { kind: "tokensDisabled" }
  // The rotation would clash with another live token's name.
  | { kind: "nameTaken" }
  // The owner already holds the most live tokens allowed.
  | { kind: "limit"; count?: number }
  // A read-write token needs the owner's password again, and this one was wrong or empty.
  | { kind: "wrongPassword" }
  // Too many password attempts for now.
  | { kind: "rateLimited" }
  // A service account's token source only: the account is disabled (409 service_account_disabled).
  // rotateMyToken never returns this.
  | { kind: "accountDisabled" }
  // A service account's token source only: the account is gone (404 service_account_not_found).
  // rotateMyToken never returns this.
  | { kind: "accountGone" }
  | { kind: "invalid" }
  | { kind: "error" }
  // The request itself failed: no answer reached us.
  | { kind: "unreachable" };

// rotateMyToken gives one of the caller's tokens a new secret and a new expiry. The old secret
// keeps working for the overlap unless stopPrevious asks for it to stop at once. A read-and-write
// token also sends the owner's password.
export async function rotateMyToken(
  id: string,
  body: RotateTokenInput,
): Promise<RotateTokenResult> {
  try {
    const { data, error, response } = await api.POST("/api/me/tokens/{id}/rotate", {
      params: { path: { id } },
      body,
    });
    if (data) {
      return {
        kind: "ok",
        token: data.token,
        secret: data.secret,
        ...(data.previousUntil ? { previousUntil: data.previousUntil } : {}),
      };
    }
    const problem = readProblem(error, response);
    if (problem.status === 404) return { kind: "notFound" };
    if (problem.status === 409) {
      if (problem.type === "api_writes_disabled") return { kind: "writesDisabled" };
      if (problem.type === "api_tokens_disabled") return { kind: "tokensDisabled" };
      if (problem.type === "token_name_taken") return { kind: "nameTaken" };
      if (problem.type === "token_limit") {
        return { kind: "limit", count: limitCount(problem.detail) };
      }
    }
    if (problem.status === 429) return { kind: "rateLimited" };
    if (problem.status === 422) {
      const wrong = problem.fields.some(
        (f) => f.location === "body.currentPassword" && f.message === "current_password_incorrect",
      );
      return wrong ? { kind: "wrongPassword" } : { kind: "invalid" };
    }
    return { kind: "error" };
  } catch {
    return { kind: "unreachable" };
  }
}

export type RevokeTokenResult = { kind: "ok" } | { kind: "error" };

// revokeMyToken ends one of the caller's tokens; its next request is refused. A
// token that is already gone counts as done: it is gone, which is what was asked.
export async function revokeMyToken(id: string): Promise<RevokeTokenResult> {
  try {
    const { error, response } = await api.DELETE("/api/me/tokens/{id}", {
      params: { path: { id } },
    });
    if (response.ok) return { kind: "ok" };
    const problem = readProblem(error, response);
    if (problem.status === 404) return { kind: "ok" };
    return { kind: "error" };
  } catch {
    return { kind: "error" };
  }
}

export type AdminRevokeTokenResult =
  | { kind: "ok" }
  // The token is unknown, already revoked or the ID is malformed (404 token_not_found).
  | { kind: "gone" }
  | { kind: "error" }
  // The request itself failed: no answer reached us.
  | { kind: "unreachable" };

// adminRevokeToken ends any token on the server as an instance admin: no password, no reason, and
// it works while API tokens are off and while the owner is disabled. A token that is gone answers
// 404 token_not_found, which the caller tells apart from a failure.
export async function adminRevokeToken(id: string): Promise<AdminRevokeTokenResult> {
  try {
    const { error, response } = await api.DELETE("/api/tokens/{id}", {
      params: { path: { id } },
    });
    if (response.ok) return { kind: "ok" };
    const problem = readProblem(error, response);
    if (problem.status === 404 && problem.type === "token_not_found") return { kind: "gone" };
    return { kind: "error" };
  } catch {
    return { kind: "unreachable" };
  }
}

// The ["settings", "api-tokens"] query: the instance switch for API tokens, what it
// is worth now, the choice kept in the database and the variable that locks it.
export const apiTokenSettingsQuery = queryOptions({
  queryKey: ["settings", "api-tokens"],
  queryFn: async () => {
    const { data } = await api.GET("/api/settings/api-tokens");
    if (!data) throw new Error("GET /api/settings/api-tokens failed");
    return data;
  },
});

export type UpdateApiTokenSettingsResult =
  | { kind: "ok"; settings: APITokenSettings }
  // TIERPLAN_API_TOKENS fixes the switch: every write is refused, the fixed value too.
  | { kind: "locked" }
  | { kind: "error" }
  // The request itself failed: no answer reached us.
  | { kind: "unreachable" };

// updateApiTokenSettings turns API tokens on or off for the instance.
export async function updateApiTokenSettings(
  enabled: boolean,
): Promise<UpdateApiTokenSettingsResult> {
  try {
    const { data, error, response } = await api.PUT("/api/settings/api-tokens", {
      body: { enabled },
    });
    if (data) return { kind: "ok", settings: data };
    const problem = readProblem(error, response);
    if (problem.status === 409 && problem.type === "api_tokens_locked") return { kind: "locked" };
    return { kind: "error" };
  } catch {
    return { kind: "unreachable" };
  }
}

export type APITokenWriteSettings = components["schemas"]["APITokenWriteSettingsBody"];

// The ["settings", "api-token-writes"] query: the instance switch that lets read-write API
// tokens write, what it is worth now, the choice kept in the database and the variable that
// locks it. A route pair of its own, apart from the API tokens switch.
export const apiTokenWritesSettingsQuery = queryOptions({
  queryKey: ["settings", "api-token-writes"],
  queryFn: async () => {
    const { data } = await api.GET("/api/settings/api-token-writes");
    if (!data) throw new Error("GET /api/settings/api-token-writes failed");
    return data;
  },
});

export type UpdateApiTokenWritesSettingsResult =
  | { kind: "ok"; settings: APITokenWriteSettings }
  // TIERPLAN_API_TOKEN_WRITES fixes the switch: every write is refused, the fixed value too.
  | { kind: "locked" }
  | { kind: "error" }
  // The request itself failed: no answer reached us.
  | { kind: "unreachable" };

// updateApiTokenWritesSettings turns write tokens on or off for the instance.
export async function updateApiTokenWritesSettings(
  enabled: boolean,
): Promise<UpdateApiTokenWritesSettingsResult> {
  try {
    const { data, error, response } = await api.PUT("/api/settings/api-token-writes", {
      body: { enabled },
    });
    if (data) return { kind: "ok", settings: data };
    const problem = readProblem(error, response);
    if (problem.status === 409 && problem.type === "api_token_writes_locked") {
      return { kind: "locked" };
    }
    return { kind: "error" };
  } catch {
    return { kind: "unreachable" };
  }
}
