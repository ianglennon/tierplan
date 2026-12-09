// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useId, useState } from "react";

import {
  conflictOf,
  useSaveVulnScanDefaults,
  useVulnScanDefaults,
  VulnPolicyError,
  type VulnScanDefaults,
} from "@/api/vuln-policy";
import { NeedsTooltip } from "@/components/needs-tooltip";
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { Spinner } from "@/components/ui/spinner";
import { Switch } from "@/components/ui/switch";
import { SettingsCard } from "@/features/environments/settings-card";
import { cronOf, type ScheduleDraft, scheduleDraftOf } from "@/features/janitor/policy-diff";
import { PolicyRow, rowIds } from "@/features/janitor/policy-row";
import { ScheduleField, type ScheduleProblem } from "@/features/janitor/schedule-field";
import { GatePolicyRows } from "@/features/vulns/gate-policy-rows";
import { ThresholdField } from "@/features/vulns/threshold-field";
import { useNeeds } from "@/hooks/use-needs";
import { useT } from "@/i18n/use-t";
import { toastSuccess } from "@/lib/toast";

// The defaults as the form holds them. A threshold is null while the score typed is not one the
// server would take.
interface Form {
  enabled: boolean;
  schedule: ScheduleDraft;
  notifyMin: number | null;
  blockMin: number | null;
  blockEnabled: boolean;
  overrideAllowed: boolean;
}

function formOf(d: VulnScanDefaults): Form {
  return {
    enabled: d.enabled,
    schedule: scheduleDraftOf(d.schedule, d.schedulePreset),
    notifyMin: d.notifyMin,
    blockMin: d.blockMin,
    blockEnabled: d.blockEnabled,
    overrideAllowed: d.overrideAllowed,
  };
}

const sameForm = (a: Form, b: Form) =>
  a.enabled === b.enabled &&
  a.schedule.preset === b.schedule.preset &&
  cronOf(a.schedule) === cronOf(b.schedule) &&
  a.notifyMin === b.notifyMin &&
  a.blockMin === b.blockMin &&
  a.blockEnabled === b.blockEnabled &&
  a.overrideAllowed === b.overrideAllowed;

// What the server last refused or could not do, drawn where the person can act on it.
export type Failure =
  | { kind: "conflict"; by: string }
  | { kind: "schedule"; problem: ScheduleProblem }
  | { kind: "threshold"; field: "notify" | "block" }
  // Blocking turned on where it cannot run: scanning is off there, or the environment is the local
  // socket and has no agent.
  | { kind: "blocking"; needs: "scanning" | "agent" }
  | { kind: "failed" };

// failureOf reads which field a refused save names. The threshold refusal names its field in the
// sentence the server words ("the notify threshold must be ..."); one that names neither is the
// general failure.
export function failureOf(e: unknown): Failure {
  if (!(e instanceof VulnPolicyError)) return { kind: "failed" };
  switch (e.type) {
    case "settings_changed":
      return { kind: "conflict", by: conflictOf(e) };
    case "invalid_schedule":
      return { kind: "schedule", problem: "invalid" };
    case "schedule_too_frequent":
      return { kind: "schedule", problem: "too_frequent" };
    case "blocking_needs_scanning":
      return { kind: "blocking", needs: "scanning" };
    case "blocking_needs_agent":
      return { kind: "blocking", needs: "agent" };
    case "policy_out_of_range": {
      const detail = (e.detail ?? "").toLowerCase();
      if (detail.includes("notify")) return { kind: "threshold", field: "notify" };
      if (detail.includes("block")) return { kind: "threshold", field: "block" };
      return { kind: "failed" };
    }
    default:
      return { kind: "failed" };
  }
}

interface FormProps {
  // The defaults as read when editing began. A save sends this snapshot's version, so a background
  // read cannot hide a conflict from the server's 409.
  initial: VulnScanDefaults;
  // Why the person may not change the defaults (NeedsTooltip); absent when they may.
  locked?: string;
  onSaved: () => void;
  onReload: () => void;
}

function ScanDefaultsForm({ initial, locked, onSaved, onReload }: FormProps) {
  const t = useT();
  const id = useId();
  const save = useSaveVulnScanDefaults();
  const canEdit = locked === undefined;
  const [base] = useState(initial);

  const saved = formOf(base);
  const [form, setForm] = useState<Form>(saved);
  const [failure, setFailure] = useState<Failure | null>(null);
  const [attempted, setAttempted] = useState(false);

  const dirty = !sameForm(form, saved);
  const thresholdsValid = form.notifyMin !== null && form.blockMin !== null;
  const scheduleBlank = cronOf(form.schedule) === "";
  const scheduleProblem: ScheduleProblem | null =
    failure?.kind === "schedule"
      ? failure.problem
      : attempted && scheduleBlank
        ? form.schedule.preset === "custom"
          ? "invalid"
          : "time_missing"
        : null;
  const thresholdError = (field: "notify" | "block") =>
    failure?.kind === "threshold" && failure.field === field
      ? t("vulns.settings.threshold.error")
      : undefined;

  function edit(patch: Partial<Form>) {
    if (!canEdit) return;
    setForm((f) => ({ ...f, ...patch }));
    setFailure(null);
  }

  async function press() {
    if (!canEdit || !dirty || !thresholdsValid || save.isPending) return;
    if (scheduleBlank) {
      setAttempted(true);
      return;
    }
    if (form.notifyMin === null || form.blockMin === null) return;
    setFailure(null);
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
        blockEnabled: form.blockEnabled,
        overrideAllowed: form.overrideAllowed,
      });
      toastSuccess(t("vulns.settings.defaults.saved"));
      onSaved();
    } catch (e) {
      setFailure(failureOf(e));
    }
  }

  const rowId = (name: string) => `${id}-${name}`;

  const saveButton = (
    <Button
      type="button"
      variant="outline"
      className="max-md:h-11 max-md:w-full"
      aria-disabled={save.isPending || !dirty || !thresholdsValid || undefined}
      onClick={() => void press()}
    >
      {save.isPending ? <Spinner aria-hidden="true" /> : null}
      {save.isPending ? t("vulns.settings.defaults.saving") : t("vulns.settings.defaults.save")}
    </Button>
  );

  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-col">
        <PolicyRow
          id={rowId("enabled")}
          label={t("vulns.settings.defaults.enabled.label")}
          helper={t("vulns.settings.defaults.enabled.help")}
        >
          <div className="flex items-center gap-3">
            <NeedsTooltip reason={locked}>
              <Switch
                id={`${rowId("enabled")}-switch`}
                checked={form.enabled}
                aria-labelledby={rowIds(rowId("enabled")).title}
                aria-describedby={rowIds(rowId("enabled")).helper}
                onCheckedChange={(on) => edit({ enabled: on })}
              />
            </NeedsTooltip>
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
            locked={locked}
            problem={scheduleProblem}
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
            locked={locked}
            error={thresholdError("notify")}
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
            locked={locked}
            error={thresholdError("block")}
            describedBy={rowIds(rowId("block")).helper}
            onChange={(blockMin) => edit({ blockMin })}
          />
        </PolicyRow>

        <GatePolicyRows
          id={rowId("gate")}
          threshold={form.blockMin}
          block={{
            checked: form.blockEnabled,
            onChange: (blockEnabled) => edit({ blockEnabled }),
            locked,
          }}
          override={{
            checked: form.overrideAllowed,
            onChange: (overrideAllowed) => edit({ overrideAllowed }),
            locked,
          }}
        />
      </div>

      <div className="flex flex-col gap-3">
        {failure?.kind === "conflict" ? (
          <Alert variant="destructive">
            <AlertDescription className="flex flex-wrap items-center gap-x-3 gap-y-2">
              <span>
                {failure.by
                  ? t("vulns.settings.conflict.message", { user: failure.by })
                  : t("vulns.settings.conflict.messageAnon")}
              </span>
              <Button
                type="button"
                variant="outline"
                className="max-md:h-11 max-md:w-full"
                onClick={onReload}
              >
                {t("vulns.settings.conflict.reload")}
              </Button>
            </AlertDescription>
          </Alert>
        ) : failure?.kind === "failed" || failure?.kind === "blocking" ? (
          <p role="alert" className="text-sm text-destructive">
            {t("vulns.settings.defaults.failed")}
          </p>
        ) : null}
        <div className="flex flex-wrap items-center gap-3">
          {canEdit ? saveButton : <NeedsTooltip reason={locked}>{saveButton}</NeedsTooltip>}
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
// them itself. One Save sends the lot with the version it read. Reading needs settings.read and
// changing settings.write; the server checks both again. Nothing is removed or stopped by a change: it
// applies from the next scan.
export function ScanDefaultsCard() {
  const t = useT();
  const defaults = useVulnScanDefaults();
  const needs = useNeeds("settings.write");
  const locked = needs.allowed ? undefined : (needs.reason ?? t("needs.instance"));
  // A new key starts the form again from the defaults as they now are: after a save, and on Reload.
  const [generation, setGeneration] = useState(0);

  async function reload() {
    await defaults.refetch();
    setGeneration((g) => g + 1);
  }

  return (
    <SettingsCard title={t("vulns.settings.defaults.title")} id="scanning-defaults">
      <p className="text-sm text-muted-foreground">{t("vulns.settings.defaults.description")}</p>
      {defaults.data ? (
        <ScanDefaultsForm
          key={generation}
          initial={defaults.data}
          locked={locked}
          onSaved={() => setGeneration((g) => g + 1)}
          onReload={() => void reload()}
        />
      ) : defaults.isPending ? (
        <div className="flex flex-col gap-4">
          <div
            role="status"
            aria-label={t("vulns.settings.defaults.loading")}
            aria-busy="true"
            className="flex flex-col gap-4"
          >
            {[0, 1, 2, 3, 4, 5].map((i) => (
              <Skeleton key={i} className="h-12 w-full" aria-hidden="true" />
            ))}
          </div>
          <div>
            <Button
              type="button"
              variant="outline"
              className="max-md:h-11 max-md:w-full"
              aria-disabled="true"
            >
              {t("vulns.settings.defaults.save")}
            </Button>
          </div>
        </div>
      ) : (
        <Alert variant="destructive">
          <AlertTitle>{t("vulns.settings.defaults.loadFailed.title")}</AlertTitle>
          <AlertDescription className="flex flex-wrap items-center gap-3">
            <span>{t("vulns.settings.defaults.loadFailed.body")}</span>
            <Button
              type="button"
              variant="outline"
              size="sm"
              disabled={defaults.isFetching}
              onClick={() => void defaults.refetch()}
            >
              {defaults.isFetching ? <Spinner aria-hidden="true" /> : null}
              {t("vulns.settings.defaults.loadFailed.retry")}
            </Button>
          </AlertDescription>
        </Alert>
      )}
    </SettingsCard>
  );
}
