// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useVulnFindings } from "@/api/vuln-findings";
import { NoAccessState } from "@/components/no-access-state";
import { Skeleton } from "@/components/ui/skeleton";
import { CveFindingsList } from "@/features/vulns/cve-findings-list";
import { VulnsDocsLink } from "@/features/vulns/docs-link";
import {
  FindingsEmpty,
  FindingsFailed,
  FindingsNotices,
  TruncationFooter,
} from "@/features/vulns/findings-notices";
import type { FindingsSearch, FindingsSearchPatch } from "@/features/vulns/findings-search";
import { type FindingsChangeOptions, FindingsToolbar } from "@/features/vulns/findings-toolbar";
import { ImageFindingsList } from "@/features/vulns/image-findings-list";
import { UnscoredSection } from "@/features/vulns/unscored-section";
import { useAnyEnvironmentPermission, useMe } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";

export type { FindingsChangeOptions };

export interface VulnerabilitiesPageProps {
  // The filters, parsed from the URL.
  search: FindingsSearch;
  // Writes a patch to the URL; a key set to undefined is taken out.
  onChange: (patch: FindingsSearchPatch, options?: FindingsChangeOptions) => void;
}

// VulnerabilitiesPage is the page of every image's findings (D-02). The order, top to bottom, is
// the title and the docs link, the toolbar, the notices, the list, the truncation footer and the
// Unscored section; the later page plans insert theirs in that order.
export function VulnerabilitiesPage({ search, onChange }: VulnerabilitiesPageProps) {
  const t = useT();
  const { data: me } = useMe();
  const allowed = useAnyEnvironmentPermission("images.read");
  const findings = useVulnFindings(search);
  const { refetch } = findings;
  const retry = () => void refetch();
  // How many rows the answer holds (image rows, or vulnerability rows with group cve), which the footer
  // compares with the total the server counted.
  const drawn =
    search.group === "cve"
      ? (findings.data?.cves?.length ?? 0)
      : (findings.data?.groups ?? []).reduce((n, g) => n + (g.images?.length ?? 0), 0);

  // A user who may read the images of no environment is told who to ask, as on the home page (D-08).
  if (!allowed) return <NoAccessState administrators={me?.administrators} />;

  return (
    <div className="flex min-w-0 flex-col gap-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h1 className="text-2xl font-semibold">{t("vulns.page.title")}</h1>
        <VulnsDocsLink className="text-sm" />
      </div>
      <FindingsToolbar search={search} answer={findings.data} onChange={onChange} />
      {findings.isPending ? (
        <FindingsSkeleton />
      ) : findings.isError ? (
        <FindingsFailed onRetry={retry} retrying={findings.isFetching} />
      ) : (
        <>
          <FindingsNotices answer={findings.data} onRetry={retry} retrying={findings.isFetching} />
          {drawn > 0 ? (
            <>
              {search.group === "cve" ? (
                <CveFindingsList answer={findings.data} search={search} />
              ) : (
                <ImageFindingsList answer={findings.data} search={search} />
              )}
              {findings.data.truncated ? (
                <TruncationFooter shown={drawn} total={findings.data.total} />
              ) : null}
            </>
          ) : (
            <FindingsEmpty
              answer={findings.data}
              search={search}
              onChange={onChange}
              onRetry={retry}
              retrying={findings.isFetching}
            />
          )}
          <UnscoredSection answer={findings.data} search={search} />
        </>
      )}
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
