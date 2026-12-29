// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery } from "@tanstack/react-query";
import { createFileRoute } from "@tanstack/react-router";

import { NoPermission } from "@/components/full-page-state";
import { ScrollArea } from "@/components/ui/scroll-area";
import { Skeleton } from "@/components/ui/skeleton";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import { fetchVersion } from "@/components/version-footer";
import { LoadFailed, linkClass } from "@/features/settings/about-shared";
import { FileVersion } from "@/features/settings/file-version";
import { InstallShape } from "@/features/settings/install-shape";
import { LastUpdate } from "@/features/settings/last-update";
import { TierPlanUpdates } from "@/features/settings/tierplan-updates";
import { UpdateReadiness } from "@/features/settings/update-readiness";
import { useFileWarningsRefresh } from "@/features/settings/use-file-warnings-refresh";
import { useSelfUpdateRefresh } from "@/features/settings/use-self-update-refresh";
import { CREDITS, creditsDocsUrl, NVD_NOTICE } from "@/features/vulns/credits";
import { useDocumentTitle, usePermission } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";
import { withBase } from "@/lib/base-path";

// The licence is an SPDX identifier, not translatable copy.
const LICENCE = "Apache-2.0";

interface Notice {
  name: string;
  version: string;
  licence: string;
}

function isNotice(v: unknown): v is Notice {
  if (typeof v !== "object" || v === null) return false;
  const r = v as Record<string, unknown>;
  return (
    typeof r.name === "string" && typeof r.version === "string" && typeof r.licence === "string"
  );
}

// The list is a static asset written at build time by scripts/gen-notices.mjs
// and served from this origin (D-16). When the file is missing the server's SPA
// fallback answers with the app shell instead, which is not a list, so that is
// an error as well.
async function fetchNotices(): Promise<Notice[]> {
  const res = await globalThis.fetch(withBase("/third-party-notices.json"));
  if (!res.ok) throw new Error(`GET /third-party-notices.json: ${res.status}`);
  const body: unknown = await res.json();
  if (!Array.isArray(body) || !body.every(isNotice)) {
    throw new Error("third-party-notices.json is not a list of notices");
  }
  return body;
}

function Notices() {
  const t = useT();
  const notices = useQuery({
    queryKey: ["third-party-notices"],
    queryFn: fetchNotices,
    staleTime: Number.POSITIVE_INFINITY,
  });

  let body = null;
  if (notices.isPending) {
    body = (
      <div aria-busy="true">
        <span className="sr-only" role="status">
          {t("settings.about.notices.loading")}
        </span>
        <Skeleton className="h-40 w-full" />
      </div>
    );
  } else if (notices.isError) {
    body = (
      <LoadFailed
        message={t("settings.about.notices.loadFailed")}
        retry={t("settings.about.notices.retry")}
        busy={notices.isFetching}
        onRetry={() => void notices.refetch()}
      />
    );
  } else {
    body = (
      <ScrollArea
        role="region"
        aria-label={t("settings.about.notices.region")}
        className="h-80 rounded-md border"
      >
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>{t("settings.about.notices.package")}</TableHead>
              <TableHead>{t("settings.about.notices.version")}</TableHead>
              <TableHead>{t("settings.about.notices.licence")}</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {notices.data.map((n) => (
              <TableRow key={`${n.name}\u0000${n.version}\u0000${n.licence}`}>
                <TableCell className="break-all whitespace-normal font-mono">{n.name}</TableCell>
                <TableCell className="font-mono">{n.version}</TableCell>
                <TableCell>{n.licence}</TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      </ScrollArea>
    );
  }

  return (
    <section className="flex flex-col gap-3" aria-labelledby="third-party-notices-heading">
      <div className="flex flex-col gap-1">
        <h2 id="third-party-notices-heading" className="text-base font-semibold">
          {t("settings.about.notices.heading")}
        </h2>
        <p className="text-xs text-muted-foreground">{t("settings.about.notices.description")}</p>
      </div>
      {body}
    </section>
  );
}

function Build() {
  const t = useT();
  const version = useQuery({
    queryKey: ["version"],
    queryFn: fetchVersion,
    staleTime: Number.POSITIVE_INFINITY,
  });

  if (version.isPending) {
    return (
      <div aria-busy="true">
        <span className="sr-only" role="status">
          {t("settings.about.loading")}
        </span>
        <Skeleton className="h-24 w-full max-w-xl" />
      </div>
    );
  }
  if (version.isError) {
    return (
      <LoadFailed
        message={t("settings.about.loadFailed")}
        retry={t("settings.about.retry")}
        busy={version.isFetching}
        onRetry={() => void version.refetch()}
      />
    );
  }

  const v = version.data;
  return (
    <dl className="grid max-w-xl grid-cols-[8rem_1fr] gap-x-4 gap-y-2">
      <dt className="text-muted-foreground">{t("settings.about.version")}</dt>
      <dd className="min-w-0 wrap-anywhere">{v.display}</dd>
      <dt className="text-muted-foreground">{t("settings.about.commit")}</dt>
      <dd className="min-w-0">
        {v.commit ? (
          <a
            href={v.sourceTreeUrl}
            target="_blank"
            rel="noopener noreferrer"
            aria-label={t("settings.about.commitAria", { sha: v.commit })}
            className={`${linkClass} break-all font-mono`}
          >
            {v.commit}
          </a>
        ) : (
          t("settings.about.commitUnknown")
        )}
      </dd>
      <dt className="text-muted-foreground">{t("settings.about.licence")}</dt>
      <dd>{LICENCE}</dd>
      <dt className="text-muted-foreground">{t("settings.about.source")}</dt>
      <dd>
        <a
          href={v.sourceUrl}
          target="_blank"
          rel="noopener noreferrer"
          aria-label={t("common.versionFooter.sourceAria")}
          className={linkClass}
        >
          {t("common.versionFooter.source")}
        </a>
      </dd>
    </dl>
  );
}

// The credits for the vulnerability data (FIND-05, D-01, D-03). The list, the names, the licences and
// the notices are static constants in credits.ts, drawn as text: nothing here is translated, fetched
// or rendered as HTML. The block depends on no request, so a hash link lands on it on first paint.
function VulnerabilityData() {
  const t = useT();
  return (
    <section
      id="vulnerability-data"
      aria-labelledby="vulnerability-data-heading"
      className="flex scroll-mt-4 flex-col gap-4"
    >
      <div className="flex flex-col gap-1">
        <h2 id="vulnerability-data-heading" className="text-base font-semibold">
          {t("settings.about.vulnData.heading")}
        </h2>
        <p className="text-xs text-muted-foreground">{t("settings.about.vulnData.description")}</p>
      </div>
      <p className="text-sm">{NVD_NOTICE}</p>
      <ul className="rounded-md border px-4">
        {CREDITS.map((c) => (
          <li key={c.name} className="flex flex-col gap-1 border-b py-2 last:border-b-0">
            <div className="flex flex-wrap items-baseline justify-between gap-x-4 gap-y-1">
              <a
                href={c.url}
                target="_blank"
                rel="noopener noreferrer"
                aria-label={t("settings.about.vulnData.sourceAria", { name: c.name })}
                className={`${linkClass} min-w-0 break-words text-sm`}
              >
                {c.name}
              </a>
              <a
                href={c.licenceUrl}
                target="_blank"
                rel="noopener noreferrer"
                aria-label={t("settings.about.vulnData.licenceAria", { licence: c.licence })}
                className={`${linkClass} min-w-0 break-words text-xs`}
              >
                {c.licence}
              </a>
            </div>
            <p className="break-words text-xs text-muted-foreground">{c.notice}</p>
          </li>
        ))}
      </ul>
      <p className="text-xs text-muted-foreground">
        {t("settings.about.vulnData.foot")}{" "}
        <a
          href={creditsDocsUrl()}
          target="_blank"
          rel="noopener noreferrer"
          aria-label={t("settings.about.vulnData.sourceAria", {
            name: t("settings.about.vulnData.footLink"),
          })}
          className={linkClass}
        >
          {t("settings.about.vulnData.footLink")}
        </a>
      </p>
    </section>
  );
}

// Settings > About (D-60, D-61, PLAT-05): the exact build, its licence, where the
// source is, whether a newer TierPlan is on offer, how the last update ended (D-41), what the
// compose or stack file named (D-31), how this TierPlan was installed and what would stop an update
// now (D-24), and every third-party notice. Anyone with settings access can read it.
function AboutTab() {
  const t = useT();
  useDocumentTitle(t("settings.about.tabTitle"));
  // The two sections under TierPlan updates follow the release that it offers (D-49).
  useSelfUpdateRefresh();
  // The bell's entry about the file follows what the section about it says.
  useFileWarningsRefresh();
  const allowed = usePermission("settings.read");
  if (!allowed) return <NoPermission />;
  return (
    <div className="flex flex-col gap-8">
      <Build />
      <TierPlanUpdates />
      <LastUpdate />
      <FileVersion />
      <InstallShape />
      <UpdateReadiness />
      <VulnerabilityData />
      <Notices />
    </div>
  );
}

export const Route = createFileRoute("/_app/settings/about")({
  component: AboutTab,
});
