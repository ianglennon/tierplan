// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import type { ScanTarget } from "@/api/vuln-scans";
import { NeedsTooltip } from "@/components/needs-tooltip";
import { Button } from "@/components/ui/button";
import { DropdownMenuItem } from "@/components/ui/dropdown-menu";
import { Progress } from "@/components/ui/progress";
import { Spinner } from "@/components/ui/spinner";
import { useEnvName } from "@/features/resources/use-env-name";
import { useScanJob } from "@/features/vulns/use-scan-job";
import { useNeeds } from "@/hooks/use-needs";
import { useT } from "@/i18n/use-t";

interface ScanNowProps {
  envId: string;
  target: ScanTarget;
  // The running scan the summary lists for this target, when a page opens while one runs, so its
  // progress shows with no press.
  runningJobId?: string;
}

// The reason Scan now is unavailable, in the words of the disabled-with-reason pattern, and the
// permission check shared by the item and the button.
function useScanNeeds(envId: string) {
  const t = useT();
  const needs = useNeeds("vulns.scan", envId);
  const envName = useEnvName(envId);
  const reason = needs.reason
    ? t("vulns.scan.needs", { needs: needs.reason, environment: envName })
    : undefined;
  return { allowed: needs.allowed, reason };
}

// ScanNowItem is "Scan now" in an actions menu (D-14). It needs vulns.scan (Operator); below that it is
// unavailable with the reason and sends nothing, and the server decides either way. While the scan
// runs it reads "Scanning…" and is busy, so a second press does nothing. The menu closes on a press
// and the control goes with it: the scan is followed and reported without it, and leaving never
// cancels.
export function ScanNowItem({ envId, target, runningJobId }: ScanNowProps) {
  const t = useT();
  const { allowed, reason } = useScanNeeds(envId);
  const scan = useScanJob(envId, target, runningJobId);
  return (
    <NeedsTooltip reason={reason}>
      <DropdownMenuItem
        className="max-md:min-h-11"
        disabled={!allowed && !reason}
        aria-busy={scan.running || undefined}
        onSelect={(event) => {
          if (!allowed) return;
          // A second press while a scan runs does nothing; nothing is sent.
          if (scan.running) {
            event.preventDefault();
            return;
          }
          scan.start();
        }}
      >
        {scan.running ? t("vulns.scan.scanning") : t("vulns.scan.scanNow")}
      </DropdownMenuItem>
    </NeedsTooltip>
  );
}

// ScanNowButton is "Scan now" as a button, on a group header of the Vulnerabilities page and on the
// environment page. Same states as the item; under 768px it takes the full width at 44px.
export function ScanNowButton({ envId, target, runningJobId }: ScanNowProps) {
  const t = useT();
  const { allowed, reason } = useScanNeeds(envId);
  const scan = useScanJob(envId, target, runningJobId);
  return (
    <NeedsTooltip reason={reason}>
      <Button
        type="button"
        variant="outline"
        size="sm"
        className="max-md:min-h-11 max-md:w-full"
        disabled={!allowed && !reason}
        aria-busy={scan.running || undefined}
        onClick={() => {
          if (!allowed || scan.running) return;
          scan.start();
        }}
      >
        {scan.running ? (
          <>
            <Spinner className="animate-none motion-safe:animate-spin" aria-hidden />
            {t("vulns.scan.scanning")}
          </>
        ) : (
          t("vulns.scan.scanNow")
        )}
      </Button>
    </NeedsTooltip>
  );
}

// ScanProgress is the progress line of a running scan: the spinner, "Scanning 3 of 7 images…" (or
// "Waiting to start…" while nothing has started), a thin bar and "Cancel scan". It draws nothing when
// no scan runs. Only the Cancel scan button cancels; unmounting never does.
export function ScanProgress({ envId, target, runningJobId }: ScanNowProps) {
  const t = useT();
  const { allowed } = useScanNeeds(envId);
  const scan = useScanJob(envId, target, runningJobId);
  if (!scan.running) return null;
  const text = scan.queued
    ? t("vulns.scan.waiting")
    : t("vulns.scan.progress", { done: scan.done, total: scan.total, count: scan.total });
  const value = scan.total > 0 ? Math.round((scan.done / scan.total) * 100) : null;
  return (
    <div className="flex flex-col gap-1.5" data-testid="scan-progress">
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
        <span className="flex items-center gap-2 text-sm text-muted-foreground">
          <Spinner className="animate-none motion-safe:animate-spin" aria-hidden />
          <span>{text}</span>
        </span>
        {allowed && scan.jobId ? (
          <Button
            type="button"
            variant="ghost"
            size="sm"
            className="max-md:min-h-11"
            disabled={scan.cancelling}
            onClick={scan.cancel}
          >
            {t("vulns.scan.cancel")}
          </Button>
        ) : null}
      </div>
      <Progress value={value} className="h-1" aria-label={text} />
    </div>
  );
}
