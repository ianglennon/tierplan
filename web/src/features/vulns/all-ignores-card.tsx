// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useRef, useState } from "react";

import { useAllVulnIgnores, type VulnIgnore } from "@/api/vuln-ignores";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { SettingsCard } from "@/features/environments/settings-card";
import { IgnoreDialog } from "@/features/vulns/ignore-dialog";
import { IgnoreList } from "@/features/vulns/ignore-list";
import { usePermission } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";

// The dialog this card has open: adding an ignore for every environment, or changing one.
type Open = { mode: "add" } | { mode: "edit"; ignore: VulnIgnore };

// AllIgnoresCard is the "Ignores for all environments" card of Settings > Vulnerabilities (D-11 card
// 3, D-13). It exists only for someone who holds vulns.ignore_all: with nothing in this page that
// could grant it, the card is not drawn even when empty, and the list is not asked for (UI-SPEC
// Interaction). The permission only decides what to show; the server checks every route again.
export function AllIgnoresCard() {
  const allowed = usePermission("vulns.ignore_all");
  return allowed ? <AllIgnoresBody /> : null;
}

function AllIgnoresBody() {
  const t = useT();
  const ignores = useAllVulnIgnores(true);
  const [open, setOpen] = useState<Open | null>(null);
  const addRef = useRef<HTMLButtonElement>(null);

  return (
    <SettingsCard title={t("vulns.settings.ignores.title")}>
      <Button
        ref={addRef}
        type="button"
        variant="outline"
        size="sm"
        className="w-fit max-md:h-11"
        onClick={() => setOpen({ mode: "add" })}
      >
        {t("vulns.settings.ignores.add")}
      </Button>

      {ignores.isPending ? (
        <div className="flex flex-col gap-2" aria-busy="true">
          <Skeleton className="h-9 w-full" />
          <Skeleton className="h-9 w-full" />
        </div>
      ) : ignores.isError ? (
        <p role="alert" className="text-sm text-status-offline-text">
          {t("vulns.settings.ignores.loadFailed")}
        </p>
      ) : (
        <IgnoreList
          ignores={ignores.data}
          emptyText={t("vulns.settings.ignores.empty")}
          canEdit
          onEdit={(ignore) => setOpen({ mode: "edit", ignore })}
        />
      )}

      {open?.mode === "add" ? (
        <IgnoreDialog
          mode="add"
          open
          onOpenChange={(next) => (next ? undefined : setOpen(null))}
          onClosed={() => addRef.current?.focus()}
        />
      ) : null}
      {open?.mode === "edit" ? (
        <IgnoreDialog
          mode="edit"
          ignore={open.ignore}
          open
          onOpenChange={(next) => (next ? undefined : setOpen(null))}
        />
      ) : null}
    </SettingsCard>
  );
}
