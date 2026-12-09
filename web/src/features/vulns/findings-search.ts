// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { envList, envParam } from "@/features/stacks/list-search";
import { z } from "@/lib/zod-config";

// The page's filter state is its URL (D-02): how the rows are grouped, the environments chosen, the
// severity chip, the fix filter, whether ignored findings show, and the search text. Whatever is in
// the address bar is parsed here and never trusted: a value that does not fit is dropped, so a bad
// link opens the page with its defaults instead of failing it (T-34-10).

export const FINDINGS_GROUP_VALUES = ["image", "cve"] as const;
export type FindingsGroup = (typeof FINDINGS_GROUP_VALUES)[number];

// The chip values. "low" is accepted from a link and read as All, because "Low and above" is every
// finding (UI-SPEC Defaults item 6); it is never written back.
export const FINDINGS_SEVERITY_VALUES = ["critical", "high", "medium"] as const;
export type FindingsSeverity = (typeof FINDINGS_SEVERITY_VALUES)[number];

export const FINDINGS_FIXABLE_VALUES = ["fixable", "nofix"] as const;
export type FindingsFixable = (typeof FINDINGS_FIXABLE_VALUES)[number];

export const DEFAULT_GROUP: FindingsGroup = "image";

// The server caps the search text at the same length.
export const MAX_FINDINGS_QUERY = 200;

export const findingsSearchSchema = z.object({
  group: z
    .enum(FINDINGS_GROUP_VALUES)
    .optional()
    .catch(undefined)
    .transform((g) => g ?? DEFAULT_GROUP),
  // A comma list of environment IDs, as the All stacks list takes them.
  env: z
    .string()
    .max(2048)
    .transform((s) => envParam(envList(s)))
    .optional()
    .catch(undefined),
  severity: z
    .enum([...FINDINGS_SEVERITY_VALUES, "low"])
    .optional()
    .catch(undefined)
    .transform((s) => (s === "low" ? undefined : s)),
  fixable: z.enum(FINDINGS_FIXABLE_VALUES).optional().catch(undefined),
  // The router reads showIgnored=true from a link as the boolean; a hand-built search may hold the
  // string. Both mean on; anything else is off.
  showIgnored: z
    .union([z.literal(true), z.literal("true")])
    .transform((): true => true)
    .optional()
    .catch(undefined),
  // The router reads a number-like search (CVE years, ports) as a number; it is text here.
  q: z
    .union([z.string(), z.number()])
    .transform((v) => String(v))
    .pipe(z.string().min(1).max(MAX_FINDINGS_QUERY))
    .optional()
    .catch(undefined),
});
export type FindingsSearch = z.output<typeof findingsSearchSchema>;

// A change to the search: a key set to undefined is taken out of the URL.
export type FindingsSearchPatch = {
  [K in keyof FindingsSearch]?: FindingsSearch[K] | undefined;
};

// findingsSearchToUrl is the search as the address bar holds it: every value that equals its default
// is left out, so the default page has a clean URL.
export function findingsSearchToUrl(search: FindingsSearchPatch): Record<string, unknown> {
  const out: Record<string, unknown> = {};
  if (search.group !== undefined && search.group !== DEFAULT_GROUP) out.group = search.group;
  if (search.env) out.env = search.env;
  if (search.severity) out.severity = search.severity;
  if (search.fixable) out.fixable = search.fixable;
  if (search.showIgnored) out.showIgnored = true;
  if (search.q) out.q = search.q;
  return out;
}

// applyFindingsPatch lays a patch over the current search and returns what the URL should hold.
export function applyFindingsPatch(
  prev: FindingsSearchPatch,
  patch: FindingsSearchPatch,
): Record<string, unknown> {
  return findingsSearchToUrl({ ...prev, ...patch });
}

// The patch that takes every filter out of the URL; the grouping stays.
export const CLEAR_FILTERS: FindingsSearchPatch = {
  env: undefined,
  severity: undefined,
  fixable: undefined,
  showIgnored: undefined,
  q: undefined,
};

// How many filters the phone's Filters button counts: the four the sheet holds. The search text sits in
// its own box beside the button and is not counted.
export function activeFilterCount(search: FindingsSearchPatch): number {
  return [search.env, search.severity, search.fixable, search.showIgnored].filter(Boolean).length;
}

// True when any filter or the search text is on, which is when Clear filters shows.
export function anyFilterOn(search: FindingsSearchPatch): boolean {
  return activeFilterCount(search) > 0 || Boolean(search.q);
}
