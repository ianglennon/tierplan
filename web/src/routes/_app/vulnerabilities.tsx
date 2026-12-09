// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { createFileRoute, stripSearchParams } from "@tanstack/react-router";

import {
  applyFindingsPatch,
  DEFAULT_GROUP,
  type FindingsSearchPatch,
  findingsSearchSchema,
} from "@/features/vulns/findings-search";
import {
  type FindingsChangeOptions,
  VulnerabilitiesPage,
} from "@/features/vulns/vulnerabilities-page";
import { useDocumentTitle } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";

function Vulnerabilities() {
  const t = useT();
  useDocumentTitle(t("vulns.page.title"));
  const search = Route.useSearch();
  const navigate = Route.useNavigate();

  // Typing replaces the history entry, so Back leaves the page and does not walk through every key; a
  // chip, switch, select or grouping change pushes one. A value equal to its default stays out of the
  // URL.
  function change(patch: FindingsSearchPatch, options?: FindingsChangeOptions) {
    void navigate({
      search: (prev) => applyFindingsPatch(prev, patch),
      replace: options?.replace === true,
    });
  }

  return <VulnerabilitiesPage search={search} onChange={change} />;
}

// The search is the page's state: grouping, environments, severity, fix, ignored and the search text
// live in the URL (D-02). The schema fills the default grouping in, and the middleware takes it out
// of the address again, so the default page keeps a clean URL.
export const Route = createFileRoute("/_app/vulnerabilities")({
  validateSearch: findingsSearchSchema,
  search: { middlewares: [stripSearchParams({ group: DEFAULT_GROUP })] },
  component: Vulnerabilities,
});
