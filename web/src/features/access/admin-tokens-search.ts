// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { z } from "@/lib/zod-config";

// The admin token list's filters live in the URL, so a filtered view is a link and survives a
// refresh. A value left out is the default: the tokens that are not revoked, of every owner, with
// no search. This file is the one place that knows how the URL maps to the API's query parameters.

export const ADMIN_TOKEN_STATUSES = ["active", "expired", "revoked", "all"] as const;
export type AdminTokenStatus = (typeof ADMIN_TOKEN_STATUSES)[number];

export const ADMIN_TOKEN_KINDS = ["user", "service"] as const;
export type AdminTokenKind = (typeof ADMIN_TOKEN_KINDS)[number];

// The longest search the server takes.
export const ADMIN_TOKEN_MAX_QUERY = 100;

// A value the schema does not know, such as one from an old or hand-edited link, is dropped, never
// an error.
export const adminTokensSearchSchema = z.object({
  status: z.enum(ADMIN_TOKEN_STATUSES).optional().catch(undefined),
  kind: z.enum(ADMIN_TOKEN_KINDS).optional().catch(undefined),
  q: z.string().trim().max(ADMIN_TOKEN_MAX_QUERY).optional().catch(undefined),
});

// The filters as the screen and the query hold them. Every member may be left out, so a caller can
// build one by hand; the schema's output is one of these.
export interface AdminTokensSearch {
  status?: AdminTokenStatus | undefined;
  kind?: AdminTokenKind | undefined;
  q?: string | undefined;
}

// adminTokensParams maps the URL's search to the list's query parameters. A search of only spaces
// is no search.
export function adminTokensParams(search: AdminTokensSearch): {
  status?: AdminTokenStatus;
  kind?: AdminTokenKind;
  q?: string;
} {
  const params: { status?: AdminTokenStatus; kind?: AdminTokenKind; q?: string } = {};
  if (search.status) params.status = search.status;
  if (search.kind) params.kind = search.kind;
  const q = search.q?.trim();
  if (q) params.q = q;
  return params;
}
