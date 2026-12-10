// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useEffect, useId, useRef, useState } from "react";

import type { EnvironmentItem } from "@/api/environments";
import { useEnvVulnIgnores, type VulnIgnore } from "@/api/vuln-ignores";
import {
  useSaveVulnScanEnvPolicy,
  useVulnScanDefaults,
  useVulnScanEnvPolicy,
  type VulnScanEnvPolicy,
  type VulnScanEnvPolicyRequest,
} from "@/api/vuln-policy";
import { NeedsTooltip } from "@/components/needs-tooltip";
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { Separator } from "@/components/ui/separator";
import { Skeleton } from "@/components/ui/skeleton";
import { Spinner } from "@/components/ui/spinner";
import { Switch } from "@/components/ui/switch";
import { SettingsCard } from "@/features/environments/settings-card";
import { cronOf, type ScheduleDraft, scheduleDraftOf } from "@/features/janitor/policy-diff";
import { PolicyRow, rowIds } from "@/features/janitor/policy-row";
import { ScheduleField, type ScheduleProblem } from "@/features/janitor/schedule-field";
import { AgentNeededSentence } from "@/features/vulns/agent-needed";
import { GatePolicyRows } from "@/features/vulns/gate-policy-rows";
import { IgnoreDialog } from "@/features/vulns/ignore-dialog";
import { IgnoreList } from "@/features/vulns/ignore-list";
import { MutedList } from "@/features/vulns/muted-list";
import { type Failure, failureOf } from "@/features/vulns/scan-defaults-card";
import { ThresholdField } from "@/features/vulns/threshold-field";
import { usePermission } from "@/hooks/use-me";
import { useNeeds } from "@/hooks/use-needs";
import { useT } from "@/i18n/use-t";
import { toastSuccess } from "@/lib/toast";

// What the person did to a field: set it for this environment, or put it back to following the
// instance default ("Use global"). A field with no edit is as saved.
type Edit<T> = { reset: true } | { set: T };

// The six fields this card edits. A threshold is null while the score typed is not one the server
// would take.
interface Draft {
  enabled?: Edit<boolean>;
  schedule?: Edit<ScheduleDraft>;
  notifyMin?: Edit<number | null>;
  blockMin?: Edit<number | null>;
  blockEnabled?: Edit<boolean>;
  overrideAllowed?: Edit<boolean>;
}
type FieldName = keyof Draft;

interface FieldView<T> {
  value: T;
  // True when this environment sets the field itself; false when it follows the instance default.
  overridden: boolean;
}

interface View {
  enabled: FieldView<boolean>;
  schedule: FieldView<ScheduleDraft>;
  notifyMin: FieldView<number | null>;
  blockMin: FieldView<number | null>;
  blockEnabled: FieldView<boolean>;
  overrideAllowed: FieldView<boolean>;
}

// The instance defaults as far as the person may read them (settings.read). Without them a field
// that is set back keeps the value it shows until the save answers with the default that applies.
interface KnownDefaults {
  enabled: boolean;
  schedule: ScheduleDraft;
  notifyMin: number;
  blockMin: number;
  blockEnabled: boolean;
  overrideAllowed: boolean;
}

const isDirty = (draft: Draft) => Object.keys(draft).length > 0;

// fieldOf draws one field: the edit if there is one, else what is saved (the override, or the value
// that applies while it follows the default).
function fieldOf<T>(
  edit: Edit<T> | undefined,
  saved: FieldView<T>,
  inherited: T | undefined,
): FieldView<T> {
  if (edit === undefined) return saved;
  if ("reset" in edit) return { value: inherited ?? saved.value, overridden: false };
  return { value: edit.set, overridden: true };
}

function viewOf(data: VulnScanEnvPolicy, defaults: KnownDefaults | undefined, draft: Draft): View {
  const eff = data.effective;
  return {
    enabled: fieldOf(
      draft.enabled,
      { value: data.enabled ?? eff.enabled, overridden: data.enabled !== null },
      defaults?.enabled,
    ),
    schedule: fieldOf(
      draft.schedule,
      {
        value: scheduleDraftOf(
          data.schedule ?? eff.schedule,
          data.schedulePreset ?? eff.schedulePreset,
        ),
        overridden: data.schedule !== null,
      },
      defaults?.schedule,
    ),
    notifyMin: fieldOf<number | null>(
      draft.notifyMin,
      { value: data.notifyMin ?? eff.notifyMin, overridden: data.notifyMin !== null },
      defaults?.notifyMin,
    ),
    blockMin: fieldOf<number | null>(
      draft.blockMin,
      { value: data.blockMin ?? eff.blockMin, overridden: data.blockMin !== null },
      defaults?.blockMin,
    ),
    blockEnabled: fieldOf(
      draft.blockEnabled,
      {
        value: data.blockEnabled ?? eff.blockEnabled,
        overridden: data.blockEnabled !== null,
      },
      defaults?.blockEnabled,
    ),
    overrideAllowed: fieldOf(
      draft.overrideAllowed,
      {
        value: data.overrideAllowed ?? eff.overrideAllowed,
        overridden: data.overrideAllowed !== null,
      },
      defaults?.overrideAllowed,
    ),
  };
}

const sameValue = (field: FieldName, a: unknown, b: unknown) =>
  field === "schedule"
    ? (a as ScheduleDraft).preset === (b as ScheduleDraft).preset &&
      cronOf(a as ScheduleDraft) === cronOf(b as ScheduleDraft)
    : a === b;

// withEdit returns the draft with one field edited, dropping the edit again when it leaves the field
// as saved (changing the switch twice is no change), and when it sets a field that follows the
// default to the value it already shows: that would only stop it following the default.
function withEdit(
  data: VulnScanEnvPolicy,
  defaults: KnownDefaults | undefined,
  draft: Draft,
  field: FieldName,
  edit: Draft[FieldName],
): Draft {
  const next: Draft = { ...draft, [field]: edit };
  const saved = viewOf(data, defaults, {})[field];
  const now = viewOf(data, defaults, next)[field];
  const unchanged = saved.overridden === now.overridden && sameValue(field, saved.value, now.value);
  const followsSameValue =
    edit !== undefined &&
    "set" in edit &&
    !saved.overridden &&
    sameValue(field, saved.value, now.value);
  if (unchanged || followsSameValue) {
    const { [field]: _dropped, ...rest } = next;
    return rest;
  }
  return next;
}

// requestOf is the save: a PUT replaces the environment's overrides, and a field left out follows
// the instance default. So every override the person did not touch goes back as it was read (this
// includes the ones this card does not show), and a field they set back goes as an explicit null.
// Nothing someone else set, or the person has no permission to change, is cleared by this save.
function requestOf(data: VulnScanEnvPolicy, draft: Draft): VulnScanEnvPolicyRequest {
  const {
    envId: _envId,
    effective: _effective,
    timezone: _timezone,
    enabled,
    schedule,
    schedulePreset,
    notifyMin,
    blockMin,
    blockEnabled,
    overrideAllowed,
    version,
    ...others
  } = data;
  const kept = Object.fromEntries(Object.entries(others).filter(([, v]) => v !== null));
  const body: VulnScanEnvPolicyRequest = { ...kept, version };

  const pick = <T,>(edit: Edit<T> | undefined, saved: T | null): T | null =>
    edit === undefined ? saved : "reset" in edit ? null : edit.set;
  const set = <K extends "enabled" | "notifyMin" | "blockMin" | "blockEnabled" | "overrideAllowed">(
    key: K,
    value: VulnScanEnvPolicyRequest[K] | null,
    touched: boolean,
  ) => {
    if (value !== null || touched) body[key] = value as never;
  };
  set("enabled", pick(draft.enabled, enabled), draft.enabled !== undefined);
  set("notifyMin", pick(draft.notifyMin, notifyMin), draft.notifyMin !== undefined);
  set("blockMin", pick(draft.blockMin, blockMin), draft.blockMin !== undefined);
  set("blockEnabled", pick(draft.blockEnabled, blockEnabled), draft.blockEnabled !== undefined);
  set(
    "overrideAllowed",
    pick(draft.overrideAllowed, overrideAllowed),
    draft.overrideAllowed !== undefined,
  );

  if (draft.schedule === undefined) {
    if (schedule !== null) body.schedule = schedule;
    if (schedulePreset !== null) body.schedulePreset = schedulePreset;
  } else if ("reset" in draft.schedule) {
    body.schedule = null;
    body.schedulePreset = null;
  } else {
    body.schedule = cronOf(draft.schedule.set);
    body.schedulePreset = draft.schedule.set.preset;
  }
  return body;
}

interface OriginProps {
  overridden: boolean;
  // The name of the field in "Use global for {field}".
  field: string;
  onReset: () => void;
  // Why the person may not change the field (NeedsTooltip); absent when they may.
  locked?: string;
}

// Origin is the line under a field's control: where its value comes from, and "Use global" once this
// environment sets it itself. It is words, never a colour alone.
function Origin({ overridden, field, onReset, locked }: OriginProps) {
  const t = useT();
  return (
    <div className="flex min-h-6 flex-wrap items-center gap-2">
      <p className="text-sm text-muted-foreground">
        {overridden ? t("vulns.envCard.originSet") : t("vulns.envCard.originInherited")}
      </p>
      {overridden ? (
        <NeedsTooltip reason={locked}>
          <Button
            type="button"
            variant="ghost"
            size="sm"
            className="max-md:h-11"
            aria-label={t("vulns.envCard.useGlobalFor", { field })}
            onClick={onReset}
          >
            {t("vulns.envCard.useGlobal")}
          </Button>
        </NeedsTooltip>
      ) : null}
    </div>
  );
}

// The dialog this card has open: adding an ignore in this environment, or changing one.
type OpenIgnore = { mode: "add" } | { mode: "edit"; ignore: VulnIgnore };

interface IgnoresSectionProps {
  env: EnvironmentItem;
  // Why the person may not change ignores here (vulns.ignore); absent when they may.
  locked?: string;
}

// IgnoresSection is "Ignores for this environment" (D-12, D-13): the environment's own ignores, with
// Add ignore, edit and remove, each acting at once. The ignores of every environment that apply here
// follow under a Separator, read-only: they change only on Settings > Vulnerabilities. The lists grow
// with the page and have no scroll area of their own.
function IgnoresSection({ env, locked }: IgnoresSectionProps) {
  const t = useT();
  const ignores = useEnvVulnIgnores(env.id);
  const [open, setOpen] = useState<OpenIgnore | null>(null);
  const addRef = useRef<HTMLButtonElement>(null);
  const own = (ignores.data ?? []).filter((i) => i.envId === env.id);
  const everywhere = (ignores.data ?? []).filter((i) => !i.envId);

  const add = (
    <Button
      ref={addRef}
      type="button"
      variant="outline"
      size="sm"
      className="w-fit max-md:h-11"
      onClick={() => setOpen({ mode: "add" })}
    >
      {t("vulns.envCard.ignoresAdd")}
    </Button>
  );

  return (
    <div className="flex flex-col gap-3">
      <h4 className="text-sm font-semibold">{t("vulns.envCard.ignoresTitle")}</h4>
      {locked === undefined ? add : <NeedsTooltip reason={locked}>{add}</NeedsTooltip>}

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
        <>
          <IgnoreList
            ignores={own}
            emptyText={t("vulns.settings.ignores.empty")}
            canEdit={locked === undefined}
            needsReason={locked}
            environmentName={env.name}
            onEdit={(ignore) => setOpen({ mode: "edit", ignore })}
          />
          {everywhere.length > 0 ? (
            <>
              <Separator />
              <p className="text-sm font-medium">{t("vulns.envCard.appliesToAll")}</p>
              <IgnoreList
                ignores={everywhere}
                emptyText=""
                canEdit={false}
                readOnly
                environmentName={env.name}
              />
            </>
          ) : null}
        </>
      )}

      {open?.mode === "add" ? (
        <IgnoreDialog
          mode="add"
          envId={env.id}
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
    </div>
  );
}

interface EnvVulnsCardProps {
  env: EnvironmentItem;
}

// EnvVulnsCard is the "Vulnerability scanning" card of an environment's settings page (D-12, S6):
// whether images are scanned there, how often, and the two score thresholds. Each field follows the
// instance default until it is changed here and says which it does; "Use global" puts one back.
// Edits are local until the one Save, which sends the version it read.
export function EnvVulnsCard({ env }: EnvVulnsCardProps) {
  const t = useT();
  const id = useId();
  // A local environment has no agent to scan with: nothing is read and nothing is set.
  const local = env.kind === "local";
  const policy = useVulnScanEnvPolicy(env.id, !local);
  const save = useSaveVulnScanEnvPolicy(env.id);
  // Each field follows its own permission (D-12), and the server checks each again. A field the
  // person may not change is read-only and says what it needs.
  const toggle = useNeeds("vulns.toggle", env.id);
  const scheduling = useNeeds("vulns.schedule", env.id);
  const policyNeeds = useNeeds("vulns.policy", env.id);
  const lockOf = (needs: { allowed: boolean; reason?: string }) =>
    needs.allowed
      ? undefined
      : t("vulns.envCard.needs", {
          needs: needs.reason ?? t("needs.role.admin"),
          environment: env.name,
        });
  const ignoreLocked = lockOf(useNeeds("vulns.ignore", env.id));
  const locks: Record<FieldName, string | undefined> = {
    enabled: lockOf(toggle),
    schedule: lockOf(scheduling),
    notifyMin: lockOf(policyNeeds),
    blockMin: lockOf(policyNeeds),
    blockEnabled: lockOf(policyNeeds),
    overrideAllowed: lockOf(policyNeeds),
  };
  // Save is open while any one field may be changed; otherwise it says what the first one needs.
  const saveLocked = Object.values(locks).every((l) => l !== undefined) ? locks.enabled : undefined;
  // What a field set back goes back to is the instance default. Reading it needs settings.read,
  // which an environment's Admin may not hold; then the field shows the value it had until the save
  // answers.
  const canReadDefaults = usePermission("settings.read");
  const instance = useVulnScanDefaults(canReadDefaults).data;
  const defaults: KnownDefaults | undefined = instance
    ? {
        enabled: instance.enabled,
        schedule: scheduleDraftOf(instance.schedule, instance.schedulePreset),
        notifyMin: instance.notifyMin,
        blockMin: instance.blockMin,
        blockEnabled: instance.blockEnabled,
        overrideAllowed: instance.overrideAllowed,
      }
    : undefined;

  // What the person has changed, and the policy it was changed from. The form is drawn from this
  // snapshot while there are edits, so a read that lands in the middle of editing does not move what
  // a save would send or the version it carries (the server refuses a save made against another).
  const [draft, setDraft] = useState<Draft>({});
  const [base, setBase] = useState<VulnScanEnvPolicy | null>(null);
  const [failure, setFailure] = useState<Failure | null>(null);
  const [attempted, setAttempted] = useState(false);
  const [focusField, setFocusField] = useState<FieldName | null>(null);
  // A threshold field keeps its own text, so it is drawn again when its field is set back.
  const [epoch, setEpoch] = useState<Record<string, number>>({});

  const data = base ?? policy.data;
  const dirty = isDirty(draft);
  const rowId = (name: string) => `${id}-${name}`;

  // The control a field's "Use global" returns focus to.
  const controlId = (field: FieldName) =>
    ({
      enabled: `${rowId("enabled")}-switch`,
      schedule: `${rowId("schedule")}-field-preset`,
      notifyMin: `${rowId("notify")}-field-band`,
      blockMin: `${rowId("block")}-field-band`,
      blockEnabled: `${rowId("gate")}-block-gate-switch`,
      overrideAllowed: `${rowId("gate")}-override-switch`,
    })[field];
  useEffect(() => {
    if (!focusField) return;
    document.getElementById(controlId(focusField))?.focus();
    setFocusField(null);
  });

  function edit(field: FieldName, value: Draft[FieldName]) {
    if (!policy.data || locks[field] !== undefined) return;
    const snapshot = base ?? policy.data;
    const next = withEdit(snapshot, defaults, draft, field, value);
    setBase(isDirty(next) ? snapshot : null);
    setDraft(next);
    setFailure(null);
  }

  function reset(field: FieldName) {
    edit(field, { reset: true } as Draft[FieldName]);
    setEpoch((e) => ({ ...e, [field]: (e[field] ?? 0) + 1 }));
    setFocusField(field);
  }

  function discard() {
    setDraft({});
    setBase(null);
    setFailure(null);
    setAttempted(false);
    setEpoch((e) => ({ ...e, notifyMin: (e.notifyMin ?? 0) + 1, blockMin: (e.blockMin ?? 0) + 1 }));
  }

  function reload() {
    discard();
    void policy.refetch();
  }

  const view = data ? viewOf(data, defaults, draft) : undefined;
  const thresholdsValid =
    view !== undefined && view.notifyMin.value !== null && view.blockMin.value !== null;
  const scheduleBlank = view !== undefined && cronOf(view.schedule.value) === "";
  const scheduleProblem: ScheduleProblem | null =
    failure?.kind === "schedule"
      ? failure.problem
      : attempted && scheduleBlank
        ? view?.schedule.value.preset === "custom"
          ? "invalid"
          : "time_missing"
        : null;
  const thresholdError = (field: "notify" | "block") =>
    failure?.kind === "threshold" && failure.field === field
      ? t("vulns.settings.threshold.error")
      : undefined;

  async function press() {
    if (!data || saveLocked !== undefined || !dirty || !thresholdsValid || save.isPending) return;
    if (scheduleBlank) {
      setAttempted(true);
      return;
    }
    setFailure(null);
    try {
      await save.mutateAsync(requestOf(data, draft));
      discard();
      toastSuccess(t("vulns.envCard.saved"));
    } catch (e) {
      setFailure(failureOf(e));
    }
  }

  const saveButton = (
    <Button
      type="button"
      variant="outline"
      className="max-md:h-11 max-md:w-full"
      aria-disabled={save.isPending || !dirty || !thresholdsValid || undefined}
      onClick={() => void press()}
    >
      {save.isPending ? <Spinner aria-hidden="true" /> : null}
      {save.isPending ? t("vulns.envCard.saving") : t("vulns.envCard.save")}
    </Button>
  );

  const enabledLabel = t("vulns.envCard.rows.enabled");
  const scheduleLabel = t("vulns.envCard.rows.schedule");
  const notifyLabel = t("vulns.envCard.rows.notify");
  const blockLabel = t("vulns.envCard.rows.block");
  const blockEnabledLabel = t("vulns.settings.gate.block.label");
  const overrideLabel = t("vulns.settings.gate.override.label");

  return (
    <SettingsCard id="vulnerability-scanning" title={t("vulns.envCard.title")}>
      <p className="text-sm text-muted-foreground">{t("vulns.envCard.description")}</p>
      {local ? (
        <AgentNeededSentence />
      ) : policy.isPending ? (
        <div
          role="status"
          aria-label={t("vulns.envCard.loading")}
          aria-busy="true"
          className="flex flex-col gap-4"
        >
          {[0, 1, 2, 3, 4, 5].map((i) => (
            <Skeleton key={i} className="h-12 w-full" aria-hidden="true" />
          ))}
        </div>
      ) : !data || !view ? (
        <Alert variant="destructive">
          <AlertTitle>{t("vulns.envCard.loadFailed.title")}</AlertTitle>
          <AlertDescription className="flex flex-wrap items-center gap-3">
            <span>{t("vulns.envCard.loadFailed.body")}</span>
            <Button
              type="button"
              variant="outline"
              size="sm"
              disabled={policy.isFetching}
              onClick={() => void policy.refetch()}
            >
              {policy.isFetching ? <Spinner aria-hidden="true" /> : null}
              {t("vulns.envCard.loadFailed.retry")}
            </Button>
          </AlertDescription>
        </Alert>
      ) : (
        <div className="flex flex-col gap-4">
          <div className="flex flex-col">
            <PolicyRow id={rowId("enabled")} label={enabledLabel}>
              <div className="flex items-center gap-3">
                <NeedsTooltip reason={locks.enabled}>
                  <Switch
                    id={`${rowId("enabled")}-switch`}
                    checked={view.enabled.value}
                    aria-labelledby={rowIds(rowId("enabled")).title}
                    onCheckedChange={(on) => edit("enabled", { set: on })}
                  />
                </NeedsTooltip>
                <span className="text-sm" aria-hidden="true">
                  {view.enabled.value
                    ? t("vulns.settings.defaults.on")
                    : t("vulns.settings.defaults.off")}
                </span>
              </div>
              <Origin
                overridden={view.enabled.overridden}
                field={enabledLabel}
                locked={locks.enabled}
                onReset={() => reset("enabled")}
              />
            </PolicyRow>

            <PolicyRow id={rowId("schedule")} label={scheduleLabel}>
              <ScheduleField
                scope="vulns"
                envId={env.id}
                id={`${rowId("schedule")}-field`}
                value={view.schedule.value}
                timezone={data.timezone}
                locked={locks.schedule}
                problem={scheduleProblem}
                onChange={(next) => edit("schedule", { set: next })}
              />
              <Origin
                overridden={view.schedule.overridden}
                field={scheduleLabel}
                locked={locks.schedule}
                onReset={() => reset("schedule")}
              />
            </PolicyRow>

            <PolicyRow id={rowId("notify")} label={notifyLabel}>
              <ThresholdField
                key={epoch.notifyMin ?? 0}
                id={`${rowId("notify")}-field`}
                label={notifyLabel}
                value={view.notifyMin.value}
                locked={locks.notifyMin}
                error={thresholdError("notify")}
                onChange={(score) => edit("notifyMin", { set: score })}
              />
              <Origin
                overridden={view.notifyMin.overridden}
                field={notifyLabel}
                locked={locks.notifyMin}
                onReset={() => reset("notifyMin")}
              />
            </PolicyRow>

            <PolicyRow id={rowId("block")} label={blockLabel} helper={t("vulns.envCard.blockHelp")}>
              <ThresholdField
                key={epoch.blockMin ?? 0}
                id={`${rowId("block")}-field`}
                label={blockLabel}
                value={view.blockMin.value}
                locked={locks.blockMin}
                error={thresholdError("block")}
                describedBy={rowIds(rowId("block")).helper}
                onChange={(score) => edit("blockMin", { set: score })}
              />
              <Origin
                overridden={view.blockMin.overridden}
                field={blockLabel}
                locked={locks.blockMin}
                onReset={() => reset("blockMin")}
              />
            </PolicyRow>

            <GatePolicyRows
              id={rowId("gate")}
              threshold={view.blockMin.value}
              scanningOff={!view.enabled.value}
              block={{
                // A 422 blocking_needs_scanning (or blocking_needs_agent), read by failureOf.
                error:
                  failure?.kind === "blocking"
                    ? failure.needs === "scanning"
                      ? t("vulns.settings.gate.block.refusedScanning", { environment: env.name })
                      : t("vulns.agent.settingsSentence")
                    : undefined,
                checked: view.blockEnabled.value,
                onChange: (on) => edit("blockEnabled", { set: on }),
                locked: locks.blockEnabled,
                origin: (
                  <Origin
                    overridden={view.blockEnabled.overridden}
                    field={blockEnabledLabel}
                    locked={locks.blockEnabled}
                    onReset={() => reset("blockEnabled")}
                  />
                ),
              }}
              override={{
                checked: view.overrideAllowed.value,
                onChange: (on) => edit("overrideAllowed", { set: on }),
                locked: locks.overrideAllowed,
                origin: (
                  <Origin
                    overridden={view.overrideAllowed.overridden}
                    field={overrideLabel}
                    locked={locks.overrideAllowed}
                    onReset={() => reset("overrideAllowed")}
                  />
                ),
              }}
            />
          </div>

          <div className="flex flex-col gap-3">
            {failure?.kind === "conflict" ? (
              <Alert variant="destructive">
                <AlertDescription className="flex flex-wrap items-center gap-x-3 gap-y-2">
                  <span>
                    {failure.by
                      ? t("vulns.envCard.conflict.message", { user: failure.by })
                      : t("vulns.envCard.conflict.messageAnon")}
                  </span>
                  <Button
                    type="button"
                    variant="outline"
                    className="max-md:h-11 max-md:w-full"
                    onClick={reload}
                  >
                    {t("vulns.envCard.conflict.reload")}
                  </Button>
                </AlertDescription>
              </Alert>
            ) : failure?.kind === "failed" ? (
              <Alert variant="destructive">
                <AlertDescription>{t("vulns.envCard.failed")}</AlertDescription>
              </Alert>
            ) : null}
            <div className="flex flex-wrap items-center gap-3">
              {saveLocked === undefined ? (
                saveButton
              ) : (
                <NeedsTooltip reason={saveLocked}>{saveButton}</NeedsTooltip>
              )}
              <p role="status" className="text-xs text-muted-foreground">
                {dirty ? t("vulns.settings.defaults.unsaved") : ""}
              </p>
            </div>
          </div>
        </div>
      )}

      <IgnoresSection env={env} locked={ignoreLocked} />

      <div className="flex flex-col gap-3">
        <h4 className="text-sm font-semibold">{t("vulns.envCard.mutedTitle")}</h4>
        <MutedList envId={env.id} />
      </div>
    </SettingsCard>
  );
}
