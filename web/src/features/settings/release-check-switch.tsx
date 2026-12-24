// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQueryClient } from "@tanstack/react-query";
import { useId, useLayoutEffect, useRef, useState } from "react";

import {
  type ReleaseState,
  releasesQuery,
  showReleaseState,
  updateReleaseSettings,
} from "@/api/releases";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { Label } from "@/components/ui/label";
import { Spinner } from "@/components/ui/spinner";
import { Switch } from "@/components/ui/switch";
import { LockedNote } from "@/features/https/locked-note";
import { linkClass } from "@/features/settings/about-shared";
import { usePermission } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";
import { toastSuccess } from "@/lib/toast";
import { cn } from "@/lib/utils";

declare const __TIERPLAN_SOURCE_URL__: string;

const KEY = "settings.about.updates.switch";

// What the check contacts and sends, on the main branch like the upgrade guide.
const CONTACTS_DOCS = `${__TIERPLAN_SOURCE_URL__}/blob/main/docs/upgrade.md#version-checks`;

// The off switch of the release check (D-19), where the thing it switches is shown. It is built like
// the write tokens switch of Settings > General: a draft, Save, and the lock of the variable. There
// is no confirmation in either direction, since nothing is lost.
export function ReleaseCheckSwitch({
  state,
  onSaveLost,
}: {
  state: ReleaseState;
  // Save left the page while it had the focus.
  onSaveLost: () => void;
}) {
  const t = useT();
  const switchId = useId();
  const labelId = useId();
  const helperId = useId();
  const lockId = useId();
  const client = useQueryClient();
  const canWrite = usePermission("settings.write");
  const [draft, setDraft] = useState<boolean | undefined>();
  const [saving, setSaving] = useState(false);
  const [failure, setFailure] = useState<string | null>(null);

  // TIERPLAN_RELEASE_CHECK fixes the switch: it shows what the variable says, nothing can be saved,
  // and the lock names the API's variable and the value kept underneath.
  const { locked } = state;
  const lockVar = locked ? state.lockVar : undefined;
  const checked = locked ? state.enabled : (draft ?? state.storedEnabled);
  const dirty = !locked && checked !== state.storedEnabled;

  async function save() {
    if (!canWrite || !dirty || saving) return;
    setSaving(true);
    setFailure(null);
    const result = await updateReleaseSettings(checked);
    if (result.kind === "ok") {
      await showReleaseState(client, result.state);
      setDraft(undefined);
      setSaving(false);
      toastSuccess(t(checked ? `${KEY}.onDone` : `${KEY}.offDone`));
      return;
    }
    setSaving(false);
    if (result.kind === "locked") {
      // A variable now fixes the switch: the draft was never applied, so it goes, the state is
      // read again and the section redraws locked. Nothing is told as a failure.
      setDraft(undefined);
      await client.invalidateQueries({ queryKey: releasesQuery.queryKey, exact: true });
      return;
    }
    setFailure(
      result.kind === "unreachable" ? "common.errors.unreachable" : "common.mutationFailed",
    );
  }

  return (
    <fieldset aria-labelledby={labelId} className="flex min-w-0 flex-col gap-4">
      <div className="flex items-center gap-2 max-md:min-h-11">
        <Switch
          id={switchId}
          checked={checked}
          onCheckedChange={(next) => {
            setFailure(null);
            setDraft(next);
          }}
          disabled={!canWrite || locked || saving}
          aria-describedby={locked && lockVar ? `${helperId} ${lockId}` : helperId}
        />
        <Label id={labelId} htmlFor={switchId}>
          {t(`${KEY}.label`)}
        </Label>
      </div>
      <div className="flex flex-col items-start gap-1">
        <p id={helperId} className="text-muted-foreground">
          {t(`${KEY}.helper`)}
        </p>
        <a
          href={CONTACTS_DOCS}
          target="_blank"
          rel="noopener noreferrer"
          aria-label={t(`${KEY}.helperLinkAria`)}
          className={cn(linkClass, "inline-flex items-center max-md:min-h-11")}
        >
          {t(`${KEY}.helperLink`)}
        </a>
      </div>
      {locked && lockVar ? (
        <LockedNote
          id={lockId}
          lock={{ var: lockVar, stored: state.storedEnabled ? "on" : "off" }}
        />
      ) : null}
      {dirty ? (
        <p className="text-xs text-muted-foreground">
          {t(checked ? `${KEY}.draftOn` : `${KEY}.draftOff`)}
        </p>
      ) : null}
      {failure && !locked ? (
        <Alert variant="destructive">
          <AlertDescription>{t(failure)}</AlertDescription>
        </Alert>
      ) : null}
      {canWrite && !locked ? (
        <div className="flex flex-wrap gap-2">
          <SaveButton
            disabled={!dirty || saving}
            saving={saving}
            onClick={() => void save()}
            onLost={onSaveLost}
          />
        </div>
      ) : null}
    </fieldset>
  );
}

// aria-disabled, not disabled, so that it keeps the focus while the write is out.
function SaveButton({
  disabled,
  saving,
  onClick,
  onLost,
}: {
  disabled: boolean;
  saving: boolean;
  onClick: () => void;
  onLost: () => void;
}) {
  const t = useT();
  const button = useRef<HTMLButtonElement>(null);
  const lost = useRef(onLost);
  lost.current = onLost;
  // Run while the button is still in the document, so that it can tell whether it had the focus.
  useLayoutEffect(() => {
    const element = button.current;
    return () => {
      if (document.activeElement === element) lost.current();
    };
  }, []);
  return (
    <Button
      ref={button}
      type="button"
      variant="outline"
      aria-disabled={disabled}
      className="h-11 md:h-8 max-md:w-full aria-disabled:cursor-not-allowed aria-disabled:opacity-50"
      onClick={onClick}
    >
      {saving ? (
        <>
          <Spinner aria-hidden="true" role="presentation" />
          {t(`${KEY}.saving`)}
        </>
      ) : (
        t(`${KEY}.save`)
      )}
    </Button>
  );
}

// While the state is not there yet: the switch and its label, disabled.
export function ReleaseCheckSwitchLoading() {
  const t = useT();
  const id = useId();
  return (
    <div className="flex items-center gap-2 max-md:min-h-11">
      <Switch id={id} disabled />
      <Label htmlFor={id}>{t(`${KEY}.label`)}</Label>
    </div>
  );
}
