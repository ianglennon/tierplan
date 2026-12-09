// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useId, useState } from "react";

import {
  useSaveVulnScanDefaults,
  useVulnScanDefaults,
  type VulnScanDefaults,
} from "@/api/vuln-policy";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { Spinner } from "@/components/ui/spinner";
import { Switch } from "@/components/ui/switch";
import { SettingsCard } from "@/features/environments/settings-card";
import { cronOf, type ScheduleDraft, scheduleDraftOf } from "@/features/janitor/policy-diff";
import { PolicyRow, rowIds } from "@/features/janitor/policy-row";
import { ScheduleField } from "@/features/janitor/schedule-field";
import { ThresholdField } from "@/features/vulns/threshold-field";
import { useT } from "@/i18n/use-t";
import { toastSuccess } from "@/lib/toast";

// The defaults as the form holds them. A threshold is null while the score typed is not one the
// server would take.
interface Form {
  enabled: boolean;
  schedule: ScheduleDraft;
  notifyMin: number | null;
  blockMin: number | null;
}

function formOf(d: VulnScanDefaults): Form {
  return {
    enabled: d.enabled,
    schedule: scheduleDraftOf(d.schedule, d.schedulePreset),
    notifyMin: d.notifyMin,
    blockMin: d.blockMin,
  };
}

const sameForm = (a: Form, b: Form) =>
  a.enabled === b.enabled &&
  a.schedule.preset === b.schedule.preset &&
  cronOf(a.schedule) === cronOf(b.schedule) &&
  a.notifyMin === b.notifyMin &&
  a.blockMin === b.blockMin;

interface FormProps {
  // The defaults as read when editing began. A save sends this snapshot's version, so a background
  // read cannot hide a conflict from the server's 409.
  base: VulnScanDefaults;
  onSaved: () => void;
}

function ScanDefaultsForm({ base, onSaved }: FormProps) {
  const t = useT();
  const id = useId();
  const save = useSaveVulnScanDefaults();

  const saved = formOf(base);
  const [form, setForm] = useState<Form>(saved);
  const [failed, setFailed] = useState(false);

  const dirty = !sameForm(form, saved);
  const thresholdsValid = form.notifyMin !== null && form.blockMin !== null;
  const scheduleBlank = cronOf(form.schedule) === "";

  function edit(patch: Partial<Form>) {
    setForm((f) => ({ ...f, ...patch }));
    setFailed(false);
  }

  async function press() {
    if (!dirty || !thresholdsValid || scheduleBlank || save.isPending) return;
    if (form.notifyMin === null || form.blockMin === null) return;
    setFailed(false);
    // A save replaces the whole of the defaults, so what this card does not edit goes back as read.
    const { timezone: _readOnly, ...rest } = base;
    try {
      await save.mutateAsync({
        ...rest,
        version: base.version,
        enabled: form.enabled,
        schedule: cronOf(form.schedule),
        schedulePreset: form.schedule.preset,
        notifyMin: form.notifyMin,
        blockMin: form.blockMin,
      });
      toastSuccess(t("vulns.settings.defaults.saved"));
      onSaved();
    } catch {
      setFailed(true);
    }
  }

  const rowId = (name: string) => `${id}-${name}`;

  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-col">
        <PolicyRow
          id={rowId("enabled")}
          label={t("vulns.settings.defaults.enabled.label")}
          helper={t("vulns.settings.defaults.enabled.help")}
        >
          <div className="flex items-center gap-3">
            <Switch
              id={`${rowId("enabled")}-switch`}
              checked={form.enabled}
              aria-labelledby={rowIds(rowId("enabled")).title}
              aria-describedby={rowIds(rowId("enabled")).helper}
              onCheckedChange={(on) => edit({ enabled: on })}
            />
            <span className="text-sm" aria-hidden="true">
              {form.enabled ? t("vulns.settings.defaults.on") : t("vulns.settings.defaults.off")}
            </span>
          </div>
        </PolicyRow>

        <PolicyRow id={rowId("schedule")} label={t("vulns.settings.defaults.schedule.label")}>
          <ScheduleField
            scope="vulns"
            id={`${rowId("schedule")}-field`}
            value={form.schedule}
            timezone={base.timezone ?? ""}
            onChange={(schedule) => edit({ schedule })}
          />
        </PolicyRow>

        <PolicyRow
          id={rowId("notify")}
          label={t("vulns.settings.defaults.notify.label")}
          helper={t("vulns.settings.defaults.notify.help")}
        >
          <ThresholdField
            id={`${rowId("notify")}-field`}
            label={t("vulns.settings.defaults.notify.label")}
            value={form.notifyMin}
            describedBy={rowIds(rowId("notify")).helper}
            onChange={(notifyMin) => edit({ notifyMin })}
          />
        </PolicyRow>

        <PolicyRow
          id={rowId("block")}
          label={t("vulns.settings.defaults.block.label")}
          helper={t("vulns.settings.defaults.block.help")}
        >
          <ThresholdField
            id={`${rowId("block")}-field`}
            label={t("vulns.settings.defaults.block.label")}
            value={form.blockMin}
            describedBy={rowIds(rowId("block")).helper}
            onChange={(blockMin) => edit({ blockMin })}
          />
        </PolicyRow>
      </div>

      <div className="flex flex-col gap-3">
        {failed ? (
          <p role="alert" className="text-sm text-destructive">
            {t("vulns.settings.defaults.failed")}
          </p>
        ) : null}
        <div className="flex flex-wrap items-center gap-3">
          <Button
            type="button"
            variant="outline"
            className="max-md:h-11 max-md:w-full"
            aria-disabled={save.isPending || !dirty || !thresholdsValid || undefined}
            onClick={() => void press()}
          >
            {save.isPending ? <Spinner aria-hidden="true" /> : null}
            {save.isPending
              ? t("vulns.settings.defaults.saving")
              : t("vulns.settings.defaults.save")}
          </Button>
          <p role="status" className="text-xs text-muted-foreground">
            {dirty ? t("vulns.settings.defaults.unsaved") : ""}
          </p>
        </div>
      </div>
    </div>
  );
}

// ScanDefaultsCard is the "Scanning defaults" card of Settings > Vulnerabilities (D-11 card 1): whether
// images are scanned, how often, and the two score thresholds, for every environment that has not set
// them itself. One Save sends the lot with the version it read.
export function ScanDefaultsCard() {
  const t = useT();
  const defaults = useVulnScanDefaults();
  // A new key starts the form again from the defaults as they now are: after a save.
  const [generation, setGeneration] = useState(0);

  return (
    <SettingsCard title={t("vulns.settings.defaults.title")} id="scanning-defaults">
      <p className="text-sm text-muted-foreground">{t("vulns.settings.defaults.description")}</p>
      {defaults.data ? (
        <ScanDefaultsForm
          key={generation}
          base={defaults.data}
          onSaved={() => setGeneration((g) => g + 1)}
        />
      ) : (
        <div
          role="status"
          aria-label={t("vulns.settings.defaults.loading")}
          aria-busy="true"
          className="flex flex-col gap-4"
        >
          {[0, 1, 2, 3].map((i) => (
            <Skeleton key={i} className="h-12 w-full" aria-hidden="true" />
          ))}
        </div>
      )}
    </SettingsCard>
  );
}
