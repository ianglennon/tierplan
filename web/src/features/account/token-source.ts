// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import type { UseQueryOptions } from "@tanstack/react-query";

import { environmentsQuery } from "@/api/environments";
import {
  type CreateTokenInput,
  type CreateTokenResult,
  createMyToken,
  myTokensQuery,
  type RevokeTokenResult,
  type RotateTokenInput,
  type RotateTokenResult,
  revokeMyToken,
  rotateMyToken,
  type TokenList,
} from "@/api/tokens";

// The one shape the token parts read from an environments answer: an id and a name per
// environment. A source that gets its environments from another route maps them onto this with
// select, so the checklist and the create form never learn where they came from.
export interface TokenEnvironments {
  items?: ReadonlyArray<{ id: string; name: string }> | null;
}

// The strings a source may replace. Each is a finished, translated sentence; a part falls back to
// its own Phase 40/41 string when the key is absent.
export interface TokenCopy {
  title?: string;
  description?: string;
  ownerNote?: string;
  accountNote?: string;
  readDescription?: string;
  writeDescription?: string;
  envAll?: string;
  envNoneVisible?: string;
  envLoadFailed?: string;
  passwordLabel?: string;
  passwordHelpCreate?: string;
  passwordHelpRotate?: string;
  // 409 service_account_disabled, and 404 on the account.
  accountDisabled?: string;
  accountGone?: string;
}

export interface TokenSummaryRow {
  label: string;
  value: string;
}

// TokenSource is where the token views get their tokens and send their changes. selfTokenSource is
// the signed-in user's own tokens (the Phase 40/41 routes); the service account's tokens card
// supplies another one. The views' layout, controls, validation and focus order do not depend on it.
export interface TokenSource {
  // The token list and its key. Created, rotated and revoked tokens invalidate this key.
  listQuery: UseQueryOptions<TokenList, Error, TokenList, string[]>;
  create: (body: CreateTokenInput) => Promise<CreateTokenResult>;
  rotate: (id: string, body: RotateTokenInput) => Promise<RotateTokenResult>;
  revoke: (id: string) => Promise<RevokeTokenResult>;
  // The environments the token's owner can see now. The fetched shape is free (any) because a source
  // may read them from another route; select maps whatever comes back onto TokenEnvironments.
  // biome-ignore lint/suspicious/noExplicitAny: the fetched shape differs per source, select unifies it
  environmentsQuery: UseQueryOptions<any, Error, TokenEnvironments, string[]>;
  copy?: TokenCopy;
  // Rows the show-once panel puts before the token's own rows.
  summaryRows?: ReadonlyArray<TokenSummaryRow>;
  // The server says the account is disabled: the caller reads the account again.
  onAccountDisabled?: () => void;
}

export const selfTokenSource: TokenSource = {
  listQuery: myTokensQuery,
  create: createMyToken,
  rotate: rotateMyToken,
  revoke: revokeMyToken,
  environmentsQuery: { ...environmentsQuery, select: (data): TokenEnvironments => data },
};
