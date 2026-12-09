// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { ChevronRight, ShieldQuestionMark } from "lucide-react";
import { useEffect, useState } from "react";

import {
  unscoredLinesOf,
  useVulnFindingLines,
  type VulnFindings,
  type VulnFindingsImage,
} from "@/api/vuln-findings";
import { Button } from "@/components/ui/button";
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import { Skeleton } from "@/components/ui/skeleton";
import { CveRowList } from "@/features/vulns/cve-findings-list";
import { FindingRows } from "@/features/vulns/finding-rows";
import type { FindingsSearch } from "@/features/vulns/findings-search";
import { WhereItRuns } from "@/features/vulns/image-findings-list";
import { useT } from "@/i18n/use-t";
import { cn } from "@/lib/utils";

// UnscoredLines loads the unscored lines of one open image, with the page's filters, and draws them
// with the scanner's severity word in place of a score.
function UnscoredLines({ image, search }: { image: VulnFindingsImage; search: FindingsSearch }) {
  const t = useT();
  const query = useVulnFindingLines(image.envId, image.key, search, true);
  if (query.isPending) {
    return (
      <div aria-busy="true" className="flex flex-col gap-2 p-3">
        {[0, 1].map((n) => (
          <Skeleton key={n} className="h-8 w-full" />
        ))}
      </div>
    );
  }
  if (query.isError) {
    return (
      <div role="alert" className="flex flex-wrap items-center gap-3 p-3 text-sm">
        <span>{t("vulns.page.lines.error")}</span>
        <Button variant="outline" size="sm" onClick={() => void query.refetch()}>
          {t("vulns.page.lines.retry")}
        </Button>
      </div>
    );
  }
  const lines = unscoredLinesOf(query.data, image.envId, image.key);
  if (lines.length === 0) {
    return <p className="p-3 text-sm text-muted-foreground">{t("vulns.page.lines.empty")}</p>;
  }
  return <FindingRows lines={lines} unscored />;
}

function UnscoredImageRow({
  image,
  search,
  open,
  onOpenChange,
}: {
  image: VulnFindingsImage;
  search: FindingsSearch;
  open: boolean;
  onOpenChange: (open: boolean) => void;
}) {
  const t = useT();
  const name = (image.names ?? [])[0] ?? image.key;
  return (
    <Collapsible open={open} onOpenChange={onOpenChange} className="border-b last:border-b-0">
      <CollapsibleTrigger asChild>
        <button
          type="button"
          aria-expanded={open}
          className="flex min-h-14 w-full items-center gap-2 px-3 py-2 text-start focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none max-md:min-h-11 max-md:flex-wrap"
        >
          <ChevronRight
            className={cn(
              "size-4 shrink-0 transition-transform motion-reduce:transition-none",
              open && "rotate-90",
            )}
            aria-hidden="true"
          />
          <span className="min-w-0 flex-1 font-mono text-sm break-all">{name}</span>
          <span className="shrink-0 text-xs text-muted-foreground">{image.envName}</span>
          <span className="shrink-0 text-xs text-muted-foreground">
            {t("vulns.page.unscored.count", { count: image.unscored })}
          </span>
        </button>
      </CollapsibleTrigger>
      <WhereItRuns image={image} />
      <CollapsibleContent className="border-t">
        <UnscoredLines image={image} search={search} />
      </CollapsibleContent>
    </Collapsible>
  );
}

function UnscoredImageList({
  images,
  search,
}: {
  images: readonly VulnFindingsImage[];
  search: FindingsSearch;
}) {
  const [open, setOpen] = useState<ReadonlySet<string>>(new Set());
  const searchKey = JSON.stringify(search);
  // biome-ignore lint/correctness/useExhaustiveDependencies: the open rows reset when the filters change
  useEffect(() => setOpen(new Set()), [searchKey]);
  return (
    <div className="overflow-hidden rounded-md border">
      {images.map((image) => {
        const key = `${image.envId}|${image.key}`;
        return (
          <UnscoredImageRow
            key={key}
            image={image}
            search={search}
            open={open.has(key)}
            onOpenChange={(next) =>
              setOpen((prev) => {
                const out = new Set(prev);
                if (next) out.add(key);
                else out.delete(key);
                return out;
              })
            }
          />
        );
      })}
    </div>
  );
}

interface UnscoredSectionProps {
  answer: VulnFindings;
  search: FindingsSearch;
}

// UnscoredSection lists the findings that have no CVSS score, apart from the scored rows (FIND-03): a
// collapsed header, the helper, and the image or vulnerability rows of the current grouping. They
// obey every filter but the severity, which the server applies, and they are in no chip, band or badge.
export function UnscoredSection({ answer, search }: UnscoredSectionProps) {
  const t = useT();
  const [open, setOpen] = useState(false);
  const unscored = answer.unscored;
  if (!unscored || unscored.total <= 0) return null;
  return (
    <Collapsible open={open} onOpenChange={setOpen} data-testid="unscored-section">
      <CollapsibleTrigger asChild>
        <button
          type="button"
          aria-expanded={open}
          className="flex min-h-9 w-full items-center gap-2 rounded-md bg-muted px-3 py-1 text-start text-sm focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none max-md:min-h-11"
        >
          <ShieldQuestionMark
            className="size-4 shrink-0 text-muted-foreground"
            aria-hidden="true"
          />
          <span className="flex-1">{t("vulns.page.unscored.heading", { n: unscored.total })}</span>
          <ChevronRight
            className={cn(
              "size-4 shrink-0 transition-transform motion-reduce:transition-none",
              open && "rotate-90",
            )}
            aria-hidden="true"
          />
        </button>
      </CollapsibleTrigger>
      <CollapsibleContent className="flex flex-col gap-3 pt-3">
        <p className="text-xs text-muted-foreground">{t("vulns.page.unscored.helper")}</p>
        {search.group === "cve" ? (
          <CveRowList rows={unscored.cves ?? []} search={search} unscored />
        ) : (
          <UnscoredImageList images={unscored.images ?? []} search={search} />
        )}
      </CollapsibleContent>
    </Collapsible>
  );
}
