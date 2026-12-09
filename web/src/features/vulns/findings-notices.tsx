// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { Link } from "@tanstack/react-router";
import { CircleDashed, ShieldCheck, ShieldOff } from "lucide-react";

import type { VulnFindings, VulnFindingsNotice } from "@/api/vuln-findings";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import {
  Empty,
  EmptyContent,
  EmptyDescription,
  EmptyHeader,
  EmptyMedia,
  EmptyTitle,
} from "@/components/ui/empty";
import { AgentNeededNotice } from "@/features/vulns/agent-needed";
import { VulnsDocsLink } from "@/features/vulns/docs-link";
import {
  CLEAR_FILTERS,
  type FindingsSearch,
  type FindingsSearchPatch,
} from "@/features/vulns/findings-search";
import { GroupHeader } from "@/features/vulns/image-findings-list";
import { hasAnyEnvironmentPermission, hasPermission, useMe } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";

// The names of environments as one sentence part.
const names = (list: readonly VulnFindingsNotice[]) => list.map((e) => e.envName).join(", ");

// useCanToggle is whether the user may switch scanning on in at least one of the environments.
function useCanToggle(list: readonly VulnFindingsNotice[] | null) {
  const { data: me } = useMe();
  if (list === null) return hasAnyEnvironmentPermission(me, "vulns.toggle");
  return list.some((e) => hasPermission(me, "vulns.toggle", e.envId));
}

// ScanSettingsLink goes to the scanning settings of one environment. For several (or none named) it goes
// to the global Vulnerabilities settings, which need settings.read: someone who administers environments
// without it goes to their Environments settings instead, which they may open.
function ScanSettingsLink({ environments }: { environments?: readonly VulnFindingsNotice[] }) {
  const t = useT();
  const { data: me } = useMe();
  const only = environments?.length === 1 ? environments[0] : undefined;
  return (
    <Button asChild variant="outline" size="sm" className="w-fit max-md:h-11">
      {only ? (
        <Link to="/settings/environments/$envId" params={{ envId: only.envId }}>
          {t("vulns.page.openSettings")}
        </Link>
      ) : hasPermission(me, "settings.read") ? (
        <Link to="/settings/vulnerabilities">{t("vulns.page.openSettings")}</Link>
      ) : (
        <Link to="/settings/environments">{t("vulns.page.openSettings")}</Link>
      )}
    </Button>
  );
}

interface FindingsNoticesProps {
  answer: VulnFindings;
  // Reads the findings again, for Retry environment.
  onRetry: () => void;
  retrying: boolean;
}

// FindingsNotices are the alerts above the list, in the UI-SPEC order, each drawn only when its list is
// not empty: a failed environment (one each), the environments that need an agent, the ones with scanning
// off and the ones with nothing scanned yet. The lists are the server's; none of these environments
// appears in a group, a chip or a count.
export function FindingsNotices({ answer, onRetry, retrying }: FindingsNoticesProps) {
  const t = useT();
  const failed = answer.failedEnvironments ?? [];
  const agentNeeded = answer.agentNeeded ?? [];
  const scanOff = answer.scanOff ?? [];
  const notScanned = answer.notScanned ?? [];
  const canToggle = useCanToggle(scanOff);
  if (failed.length + agentNeeded.length + scanOff.length + notScanned.length === 0) return null;
  return (
    <div className="flex flex-col gap-2">
      {failed.map((e) => (
        <Alert key={e.envId} variant="destructive" role="alert">
          <AlertDescription className="flex flex-wrap items-center gap-3">
            <span>{t("vulns.page.notice.failedEnv", { name: e.envName })}</span>
            <Button variant="outline" size="sm" disabled={retrying} onClick={onRetry}>
              {t("vulns.page.retryEnvironment")}
            </Button>
          </AlertDescription>
        </Alert>
      ))}
      <AgentNeededNotice environments={agentNeeded} />
      {scanOff.length > 0 ? (
        <Alert>
          <ShieldOff aria-hidden="true" />
          <AlertDescription className="flex flex-col gap-2">
            <span className="wrap-anywhere">
              {t("vulns.page.notice.scanOff", { count: scanOff.length, names: names(scanOff) })}
            </span>
            {canToggle ? <ScanSettingsLink environments={scanOff} /> : null}
          </AlertDescription>
        </Alert>
      ) : null}
      {notScanned.length > 0 ? (
        <Alert>
          <CircleDashed aria-hidden="true" />
          <AlertDescription className="wrap-anywhere">
            {t("vulns.page.notice.partlyScanned", {
              count: notScanned.length,
              names: names(notScanned),
            })}
          </AlertDescription>
        </Alert>
      ) : null}
    </div>
  );
}

// FindingsFailed is what stands in for the list when no environment could be read.
export function FindingsFailed({ onRetry, retrying }: { onRetry: () => void; retrying: boolean }) {
  const t = useT();
  return (
    <Empty>
      <EmptyHeader>
        <EmptyTitle role="heading" aria-level={2}>
          {t("vulns.page.nothingToShow")}
        </EmptyTitle>
        <EmptyDescription>{t("vulns.page.empty.allFailed.body")}</EmptyDescription>
      </EmptyHeader>
      <EmptyContent>
        <Button variant="outline" size="sm" disabled={retrying} onClick={onRetry}>
          {t("vulns.page.retryEnvironments")}
        </Button>
      </EmptyContent>
    </Empty>
  );
}

interface FindingsEmptyProps {
  answer: VulnFindings;
  search: FindingsSearch;
  onChange: (patch: FindingsSearchPatch) => void;
  onRetry: () => void;
  retrying: boolean;
}

// FindingsEmpty is what the page says when no image row is drawn. Each state has its own words and
// none but the first two says nothing was found: the clean copies are drawn only when the answer's
// coverage is complete, because a list that is empty for want of a scan, a setting, an agent or a read
// is not a list of clean images (D-06, T-34-41).
export function FindingsEmpty({ answer, search, onChange, onRetry, retrying }: FindingsEmptyProps) {
  const t = useT();
  const failed = answer.failedEnvironments ?? [];
  const scanOff = answer.scanOff ?? [];
  const notScanned = answer.notScanned ?? [];
  const agentNeeded = answer.agentNeeded ?? [];
  const canToggleOff = useCanToggle(scanOff);
  const canToggleAny = useCanToggle(null);
  // An environment that failed, needs an agent, has scanning off or has nothing scanned is named in a notice
  // above: the all-clear covers only the environments that were read.
  const unread = failed.length + agentNeeded.length + scanOff.length + notScanned.length > 0;
  const filtered = Boolean(
    search.env || search.severity || search.fixable || search.showIgnored || search.q,
  );
  let cleanBody: string;
  if (filtered) {
    cleanBody = unread
      ? t("vulns.page.empty.cleanFiltered.bodyPartial")
      : t("vulns.page.empty.cleanFiltered.body");
  } else {
    cleanBody = unread ? t("vulns.page.empty.clean.bodyPartial") : t("vulns.page.empty.clean.body");
  }

  if (answer.coverage === "complete") {
    return (
      <Empty>
        <EmptyHeader>
          <EmptyMedia variant="icon">
            <ShieldCheck aria-hidden="true" data-testid="vuln-icon-ShieldCheck" />
          </EmptyMedia>
          <EmptyTitle role="heading" aria-level={2}>
            {filtered
              ? t("vulns.page.empty.cleanFiltered.title")
              : t("vulns.page.empty.clean.title")}
          </EmptyTitle>
          <EmptyDescription>
            {cleanBody} {filtered ? null : <VulnsDocsLink />}
          </EmptyDescription>
        </EmptyHeader>
        {filtered ? (
          <EmptyContent>
            <Button
              variant="outline"
              size="sm"
              className="max-md:h-11"
              onClick={() => onChange(CLEAR_FILTERS)}
            >
              {t("vulns.page.clearFilters")}
            </Button>
          </EmptyContent>
        ) : null}
      </Empty>
    );
  }

  if (answer.coverage === "partial") {
    return (
      <Empty>
        <EmptyHeader>
          <EmptyMedia variant="icon">
            <CircleDashed aria-hidden="true" />
          </EmptyMedia>
          <EmptyTitle role="heading" aria-level={2}>
            {t("vulns.page.empty.partialNoRows.title")}
          </EmptyTitle>
          <EmptyDescription>
            {t("vulns.page.empty.partialNoRows.body", { count: answer.unscannedImages })}
          </EmptyDescription>
        </EmptyHeader>
      </Empty>
    );
  }

  // No image has a result. Every environment that was asked failed: say so, with the way to retry.
  if (failed.length > 0 && scanOff.length + notScanned.length + agentNeeded.length === 0) {
    return <FindingsFailed onRetry={onRetry} retrying={retrying} />;
  }

  // Every readable environment has scanning off.
  if (scanOff.length > 0 && notScanned.length === 0 && failed.length === 0) {
    return (
      <Empty>
        <EmptyHeader>
          <EmptyMedia variant="icon">
            <ShieldOff aria-hidden="true" />
          </EmptyMedia>
          <EmptyTitle role="heading" aria-level={2}>
            {t("vulns.page.empty.scanOff.title")}
          </EmptyTitle>
          <EmptyDescription>
            {canToggleOff
              ? t("vulns.page.empty.scanOff.body")
              : t("vulns.page.empty.scanOff.askAdmin")}
          </EmptyDescription>
        </EmptyHeader>
        {canToggleOff ? (
          <EmptyContent>
            <ScanSettingsLink environments={scanOff} />
          </EmptyContent>
        ) : null}
      </Empty>
    );
  }

  // Nothing has finished a scan: the environments with images are listed below, each with its Scan now.
  return (
    <div className="flex flex-col gap-4">
      <Empty>
        <EmptyHeader>
          <EmptyMedia variant="icon">
            <CircleDashed aria-hidden="true" />
          </EmptyMedia>
          <EmptyTitle role="heading" aria-level={2}>
            {t("vulns.page.empty.nothingScanned.title")}
          </EmptyTitle>
          <EmptyDescription>{t("vulns.page.empty.nothingScanned.body")}</EmptyDescription>
        </EmptyHeader>
        <EmptyContent>
          {canToggleAny ? <ScanSettingsLink /> : null}
          <VulnsDocsLink />
        </EmptyContent>
      </Empty>
      {notScanned.map((e) => (
        <section key={e.envId} aria-label={e.envName} className="overflow-hidden rounded-md border">
          <GroupHeader
            group={{ envId: e.envId, envName: e.envName, images: [] }}
            captionTip={false}
          />
        </section>
      ))}
    </div>
  );
}

// TruncationFooter says the list shows only the first rows of a longer answer.
export function TruncationFooter({ shown, total }: { shown: number; total: number }) {
  const t = useT();
  if (total <= shown) return null;
  return (
    <p className="text-sm text-muted-foreground">{t("vulns.page.truncated", { shown, total })}</p>
  );
}
