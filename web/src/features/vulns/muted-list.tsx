// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useUnmuteVulnAlerts, useVulnMutes, type VulnAlertMute } from "@/api/vuln-mutes";
import { NeedsTooltip } from "@/components/needs-tooltip";
import { Button } from "@/components/ui/button";
import { Item, ItemActions, ItemContent, ItemGroup, ItemTitle } from "@/components/ui/item";
import { Skeleton } from "@/components/ui/skeleton";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { useEnvName } from "@/features/resources/use-env-name";
import { useNeeds } from "@/hooks/use-needs";
import { useT } from "@/i18n/use-t";

interface MutedListProps {
  envId: string;
}

const dateFormat = () => new Intl.DateTimeFormat(undefined, { dateStyle: "medium" });

// MutedList is the "Muted alerts" section of an environment's card (D-12 row 5, D-16): one row for each
// repository whose alerts are muted, with who muted it and when, and "Unmute alerts" for a person with
// vulns.ignore. It is how a mute stays visible after its toast has gone (T-34-20). It grows with the
// page and has no scroll area of its own. The list is the server's: a row leaves after the refetch the
// unmute asks for, not before.
export function MutedList({ envId }: MutedListProps) {
  const t = useT();
  const mutes = useVulnMutes(envId);
  const unmute = useUnmuteVulnAlerts(envId);
  const needs = useNeeds("vulns.ignore", envId);
  const envName = useEnvName(envId);
  const reason = needs.reason
    ? t("vulns.mute.needs", { needs: needs.reason, environment: envName })
    : undefined;

  if (mutes.isPending) {
    return (
      <ItemGroup aria-busy="true" className="gap-2">
        <Skeleton role="listitem" className="h-12 w-full" />
        <Skeleton role="listitem" className="h-12 w-full" />
      </ItemGroup>
    );
  }
  if (mutes.isError) {
    return (
      <div role="alert" className="flex flex-wrap items-center gap-2 text-sm">
        <p>{t("vulns.mute.listFailed")}</p>
        <Button
          type="button"
          variant="outline"
          size="sm"
          className="max-md:min-h-11"
          onClick={() => void mutes.refetch()}
        >
          {t("common.errors.retry")}
        </Button>
      </div>
    );
  }
  const items: readonly VulnAlertMute[] = mutes.data;
  if (items.length === 0) {
    return <p className="text-sm text-muted-foreground">{t("vulns.mute.emptyList")}</p>;
  }

  return (
    <ItemGroup className="gap-2">
      {items.map((mute) => {
        const name = mute.repository || t("vulns.mute.unnamed");
        const ariaName = mute.repository || t("vulns.mute.unnamedAria");
        const when = dateFormat().format(new Date(mute.mutedAt));
        const busy = unmute.isPending && unmute.variables === mute.repository;
        return (
          <Item key={mute.repository || "-"} variant="outline" size="sm" role="listitem">
            <ItemContent className="min-w-0">
              <ItemTitle className="w-full max-w-full min-w-0 font-mono">
                <Tooltip>
                  <TooltipTrigger asChild>
                    <span className="block min-w-0 truncate">{name}</span>
                  </TooltipTrigger>
                  <TooltipContent>{name}</TooltipContent>
                </Tooltip>
              </ItemTitle>
              <p className="text-xs text-muted-foreground">
                {mute.mutedBy
                  ? t("vulns.mute.mutedBy", { who: mute.mutedBy, date: when })
                  : t("vulns.mute.mutedOn", { date: when })}
              </p>
            </ItemContent>
            <ItemActions>
              <NeedsTooltip reason={reason}>
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  className="max-md:min-h-11"
                  aria-label={t("vulns.mute.unmuteFor", { repository: ariaName })}
                  disabled={(!needs.allowed && !needs.reason) || busy}
                  aria-busy={busy || undefined}
                  onClick={() => {
                    if (!needs.allowed) return;
                    unmute.mutate(mute.repository);
                  }}
                >
                  {t("vulns.mute.unmute")}
                </Button>
              </NeedsTooltip>
            </ItemActions>
          </Item>
        );
      })}
    </ItemGroup>
  );
}
