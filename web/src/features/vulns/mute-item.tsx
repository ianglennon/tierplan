// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { BellOff } from "lucide-react";

import { useMuteVulnAlerts, useUnmuteVulnAlerts } from "@/api/vuln-mutes";
import { DropdownMenuItem } from "@/components/ui/dropdown-menu";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { useNeeds } from "@/hooks/use-needs";
import { useT } from "@/i18n/use-t";

interface MuteItemProps {
  envId: string;
  // The image's repository without tag or digest, as the findings route sends it. Empty for images with
  // no name.
  repository: string;
  // Whether the row's alerts are muted now, from the findings the server sent.
  muted: boolean;
}

// MuteItem is "Mute alerts" or, for a muted row, "Unmute alerts" in the menu of a by-image row (D-16,
// S9). It is drawn only with vulns.ignore on the environment, and the server checks again. A press
// sends at once, with no dialog: a mute only stops alerts, so it is undone from the toast. The
// toasts and the refresh belong to the mutations, since the menu has gone before the answer. A mute
// touches the findings and the mute list only, never the summary or the image list, so badges and
// counts stay where they are.
export function MuteItem({ envId, repository, muted }: MuteItemProps) {
  const t = useT();
  const { allowed } = useNeeds("vulns.ignore", envId);
  const mute = useMuteVulnAlerts(envId);
  const unmute = useUnmuteVulnAlerts(envId);
  if (!allowed) return null;
  const pending = mute.isPending || unmute.isPending;
  const item = (
    <DropdownMenuItem
      className="max-md:min-h-11"
      disabled={pending}
      aria-busy={pending || undefined}
      onSelect={(event) => {
        // A second press while the first is out does nothing; nothing is sent.
        if (pending) {
          event.preventDefault();
          return;
        }
        if (muted) unmute.mutate(repository);
        else mute.mutate(repository);
      }}
    >
      {muted ? t("vulns.mute.unmute") : t("vulns.mute.mute")}
    </DropdownMenuItem>
  );
  // The explanation belongs to muting; a muted row's item says what it does in its own words.
  if (muted) return item;
  return (
    <Tooltip>
      <TooltipTrigger asChild>{item}</TooltipTrigger>
      <TooltipContent side="left">{t("vulns.mute.tooltip")}</TooltipContent>
    </Tooltip>
  );
}

// MutedMarker is the "Muted" mark beside the name of an image whose alerts are muted: a BellOff icon and
// the word, so the state never rests on the icon alone. Badges and counts still show the findings, which
// the tooltip says. It is not a control: it sits inside the row's own button.
export function MutedMarker() {
  const t = useT();
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <span className="inline-flex shrink-0 items-center gap-1 text-xs font-normal text-muted-foreground">
          <BellOff className="size-3" aria-hidden="true" />
          {t("vulns.mute.marker")}
        </span>
      </TooltipTrigger>
      <TooltipContent>{t("vulns.mute.markerTooltip")}</TooltipContent>
    </Tooltip>
  );
}
