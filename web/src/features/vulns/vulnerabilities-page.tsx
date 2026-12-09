// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { NoAccessState } from "@/components/no-access-state";
import { VulnsDocsLink } from "@/features/vulns/docs-link";
import type { FindingsSearch, FindingsSearchPatch } from "@/features/vulns/findings-search";
import { useAnyEnvironmentPermission, useMe } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";

// How a change reaches the URL. Typing in the search replaces the history entry; a chip, switch,
// select or grouping change pushes one, so Back returns to the previous filters.
export interface FindingsChangeOptions {
  replace?: boolean;
}

export interface VulnerabilitiesPageProps {
  // The filters, parsed from the URL.
  search: FindingsSearch;
  // Writes a patch to the URL; a key set to undefined is taken out.
  onChange: (patch: FindingsSearchPatch, options?: FindingsChangeOptions) => void;
}

// VulnerabilitiesPage is the page of every image's findings (D-02). The order, top to bottom, is
// the title and the docs link, the toolbar, the notices, the list, the truncation footer and the
// Unscored section; the later page plans insert theirs in that order.
export function VulnerabilitiesPage(_props: VulnerabilitiesPageProps) {
  const t = useT();
  const { data: me } = useMe();
  const allowed = useAnyEnvironmentPermission("images.read");

  // A user who may read the images of no environment is told who to ask, as on the home page (D-08).
  if (!allowed) return <NoAccessState administrators={me?.administrators} />;

  return (
    <div className="flex min-w-0 flex-col gap-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h1 className="text-2xl font-semibold">{t("vulns.page.title")}</h1>
        <VulnsDocsLink className="text-sm" />
      </div>
    </div>
  );
}
