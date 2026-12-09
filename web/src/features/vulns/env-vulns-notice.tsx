// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useVulnSummary } from "@/api/vulns";
import { useNow } from "@/components/relative-time";
import { AgentNeededAlert } from "@/features/vulns/agent-needed";
import { ScanNowButton, ScanProgress } from "@/features/vulns/scan-now";
import { useScanJob } from "@/features/vulns/use-scan-job";
import { usePermission } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";
import { formatRelative } from "@/lib/format";

const TARGET = { kind: "environment" } as const;

// ScanRow is the dashboard's line for an environment that can be scanned: when it was last scanned, and
// Scan now, which gives way to the progress line while a scan of the environment runs. It draws nothing
// with scanning off, and nothing for someone who may not read the environment's findings. An environment
// the server's summary calls local gets the Agent needed Alert, never Scan now.
function ScanRow({ envId }: { envId: string }) {
  const t = useT();
  const now = useNow();
  const allowed = usePermission("images.read", envId);
  const summary = useVulnSummary(envId, undefined, { enabled: allowed });
  const data = summary.data;
  // A scan the summary lists survives a reload: its job ID is the one the progress follows.
  const listed = data?.scans?.find((s) => s.scope === "environment");
  const scan = useScanJob(envId, TARGET, listed?.jobId);
  if (!allowed || !data) return null;
  // The server says this is the local socket even where the environment list did not.
  if (data.local) return <AgentNeededAlert envId={envId} />;
  if (!data.scanOn) return null;
  const when = data.lastScanAt ? formatRelative(data.lastScanAt, new Date(now), t) : "";
  const caption = when ? t("vulns.page.lastScan", { when }) : t("vulns.page.notScannedYet");
  return (
    <div className="flex flex-wrap items-center gap-x-4 gap-y-2" data-testid="env-vulns-notice">
      {scan.running ? (
        <ScanProgress envId={envId} target={TARGET} runningJobId={listed?.jobId} />
      ) : (
        <>
          <span className="text-xs text-muted-foreground">{caption}</span>
          <ScanNowButton envId={envId} target={TARGET} />
        </>
      )}
    </div>
  );
}

interface EnvVulnsNoticeProps {
  envId: string;
  // The environment's kind from the environment list, or undefined while it is not known.
  kind?: string;
}

// EnvVulnsNotice sits directly under the environment dashboard's header (S3, D-14): the Agent needed
// Alert for a local environment, the last scan with Scan now for one that can be scanned, and nothing
// until the environment's kind is known. The server says which an environment is: the Alert follows the
// environment's kind, and the scan row also answers to the summary's own local flag, so neither a refetch
// nor another environment's scan turns a local environment into a scannable or a clean one.
export function EnvVulnsNotice({ envId, kind }: EnvVulnsNoticeProps) {
  if (kind === undefined) return null;
  if (kind === "local") return <AgentNeededAlert envId={envId} />;
  return <ScanRow envId={envId} />;
}
