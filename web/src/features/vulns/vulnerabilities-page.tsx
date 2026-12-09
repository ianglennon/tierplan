// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useVulnFindings } from "@/api/vuln-findings";
import { NoAccessState } from "@/components/no-access-state";
import { Button } from "@/components/ui/button";
import {
  Empty,
  EmptyContent,
  EmptyDescription,
  EmptyHeader,
  EmptyTitle,
} from "@/components/ui/empty";
import { Skeleton } from "@/components/ui/skeleton";
import { VulnsDocsLink } from "@/features/vulns/docs-link";
import type { FindingsSearch, FindingsSearchPatch } from "@/features/vulns/findings-search";
import { ImageFindingsList } from "@/features/vulns/image-findings-list";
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
export function VulnerabilitiesPage({ search }: VulnerabilitiesPageProps) {
  const t = useT();
  const { data: me } = useMe();
  const allowed = useAnyEnvironmentPermission("images.read");
  const findings = useVulnFindings(search);

  // A user who may read the images of no environment is told who to ask, as on the home page (D-08).
  if (!allowed) return <NoAccessState administrators={me?.administrators} />;

  return (
    <div className="flex min-w-0 flex-col gap-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h1 className="text-2xl font-semibold">{t("vulns.page.title")}</h1>
        <VulnsDocsLink className="text-sm" />
      </div>
      {findings.isPending ? (
        <FindingsSkeleton />
      ) : findings.isError ? (
        <Empty>
          <EmptyHeader>
            <EmptyTitle>{t("vulns.page.nothingToShow")}</EmptyTitle>
            <EmptyDescription>{t("vulns.page.empty.allFailed.body")}</EmptyDescription>
          </EmptyHeader>
          <EmptyContent>
            <Button variant="outline" size="sm" onClick={() => void findings.refetch()}>
              {t("vulns.page.retryEnvironments")}
            </Button>
          </EmptyContent>
        </Empty>
      ) : search.group === "image" ? (
        <ImageFindingsList answer={findings.data} search={search} />
      ) : null}
    </div>
  );
}

// FindingsSkeleton stands in for the list while the first answer loads: three environment headers with
// three rows each. The toolbar above it stays usable.
function FindingsSkeleton() {
  const t = useT();
  return (
    <div aria-busy="true" className="flex flex-col gap-4">
      <span className="sr-only">{t("vulns.page.loading")}</span>
      {[0, 1, 2].map((group) => (
        <div key={group} className="overflow-hidden rounded-md border">
          <Skeleton className="h-9 w-full rounded-none" />
          {[0, 1, 2].map((row) => (
            <Skeleton key={row} className="mx-3 my-2 h-10 w-[calc(100%-1.5rem)]" />
          ))}
        </div>
      ))}
    </div>
  );
}
