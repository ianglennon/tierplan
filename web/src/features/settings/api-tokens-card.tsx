// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useId, useRef, useState } from "react";

import { type APITokenSettings, apiTokenSettingsQuery, updateApiTokenSettings } from "@/api/tokens";
import { Alert, AlertDescription } from "@/components/ui/alert";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Label } from "@/components/ui/label";
import { Skeleton } from "@/components/ui/skeleton";
import { Spinner } from "@/components/ui/spinner";
import { Switch } from "@/components/ui/switch";
import { LockedNote } from "@/features/https/locked-note";
import { usePermission } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";
import { toastSuccess } from "@/lib/toast";

// 44px targets under 768px (D-64), the dense 32px size from there up.
const TOUCH_HEIGHT = "h-11 md:h-8";

const HELPER_ID = "api-tokens-helper";
// The two lock lines of the Switch while TIERPLAN_API_TOKENS fixes it.
const LOCK_ID = "api-tokens-lock";

function ApiTokensBody({ settings }: { settings: APITokenSettings }) {
  const t = useT();
  const switchId = useId();
  const queryClient = useQueryClient();
  const canWrite = usePermission("settings.write");
  const [draft, setDraft] = useState<boolean | undefined>();
  const [saving, setSaving] = useState(false);
  const [failure, setFailure] = useState<string | null>(null);
  const [confirmOpen, setConfirmOpen] = useState(false);
  // Set synchronously when a save starts. Confirming closes the dialog in the same click, and that
  // close handler would read the stale `saving` of its own render and drop the draft, so the switch
  // would snap back to On during the save and after a failure.
  const committing = useRef(false);

  // TIERPLAN_API_TOKENS fixes the switch (D-11): it shows what the variable says, nothing can
  // be saved, and the lock says which variable (the API's) and what is kept underneath. The
  // server answers every write while locked with 409, so the card never sends one.
  const lockVar = settings.locked ? settings.lockVar : undefined;
  const locked = settings.locked;
  const checked = locked ? settings.enabled : (draft ?? settings.storedEnabled);
  // Save waits for a change: the draft must differ from the choice kept in the database.
  const dirty = !locked && checked !== settings.storedEnabled;

  async function commit(enabled: boolean) {
    if (!canWrite || locked || saving) return;
    committing.current = true;
    setSaving(true);
    setFailure(null);
    const result = await updateApiTokenSettings(enabled);
    committing.current = false;
    setSaving(false);
    if (result.kind === "ok") {
      queryClient.setQueryData(apiTokenSettingsQuery.queryKey, result.settings);
      void queryClient.invalidateQueries({ queryKey: ["settings", "api-tokens"] });
      void queryClient.invalidateQueries({ queryKey: ["tokens", "mine"] });
      setDraft(undefined);
      toastSuccess(t(enabled ? "settings.apiTokens.onDone" : "settings.apiTokens.offDone"));
      return;
    }
    if (result.kind === "locked") {
      // A variable now fixes the switch: the draft was never applied, so it goes, the setting
      // is read again and the card redraws locked. Nothing is told as a failure.
      setDraft(undefined);
      void queryClient.invalidateQueries({ queryKey: ["settings", "api-tokens"] });
      return;
    }
    setFailure(
      result.kind === "unreachable" ? "common.errors.unreachable" : "common.mutationFailed",
    );
  }

  const submit = () => {
    if (!canWrite || locked || !dirty || saving) return;
    // Turning off ends every token at once (T-40-37): ask first. Turning on saves directly.
    if (!checked) setConfirmOpen(true);
    else void commit(true);
  };

  return (
    <div className="flex flex-col gap-4">
      {canWrite ? null : (
        <p className="text-xs text-muted-foreground">{t("settings.general.readOnly")}</p>
      )}
      <div className="flex items-center gap-2 max-md:min-h-11">
        <Switch
          id={switchId}
          checked={checked}
          onCheckedChange={(next) => {
            setFailure(null);
            setDraft(next);
          }}
          disabled={!canWrite || locked || saving}
          aria-describedby={locked ? `${HELPER_ID} ${LOCK_ID}` : HELPER_ID}
        />
        <Label htmlFor={switchId}>{t("settings.apiTokens.switch")}</Label>
      </div>
      <p id={HELPER_ID} className="text-sm text-muted-foreground">
        {t("settings.apiTokens.helper")}
      </p>
      {locked && lockVar ? (
        <LockedNote
          id={LOCK_ID}
          lock={{ var: lockVar, stored: settings.storedEnabled ? "on" : "off" }}
        />
      ) : null}
      {dirty ? (
        <p className="text-xs text-muted-foreground">
          {t(checked ? "settings.apiTokens.draftOn" : "settings.apiTokens.draftOff")}
        </p>
      ) : null}
      {failure ? (
        <Alert variant="destructive">
          <AlertDescription>{t(failure)}</AlertDescription>
        </Alert>
      ) : null}
      {canWrite && !locked ? (
        <div className="flex flex-wrap gap-2">
          <Button
            type="button"
            variant="outline"
            aria-disabled={!dirty || saving}
            className={`${TOUCH_HEIGHT} max-md:w-full aria-disabled:cursor-not-allowed aria-disabled:opacity-50`}
            onClick={submit}
          >
            {saving ? (
              <>
                <Spinner aria-hidden="true" role="presentation" />
                {t("settings.apiTokens.saving")}
              </>
            ) : (
              t("settings.apiTokens.save")
            )}
          </Button>
        </div>
      ) : null}
      <AlertDialog
        open={confirmOpen}
        onOpenChange={(open) => {
          setConfirmOpen(open);
          // Cancel, Esc or a click outside: nothing is sent and the switch goes back. Confirming
          // keeps the draft until the save settles: success or a lock clears it in commit, and a
          // failure keeps it with the error, so Save can retry.
          if (!open && !committing.current) setDraft(undefined);
        }}
      >
        <AlertDialogContent className="sm:max-w-120">
          <AlertDialogHeader>
            <AlertDialogTitle>{t("settings.apiTokens.confirm.title")}</AlertDialogTitle>
            <AlertDialogDescription>{t("settings.apiTokens.confirm.body")}</AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel className="max-md:h-11">
              {t("settings.apiTokens.confirm.cancel")}
            </AlertDialogCancel>
            <AlertDialogAction className="max-md:h-11" onClick={() => void commit(false)}>
              {t("settings.apiTokens.confirm.confirm")}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}

// While the setting is not there yet: the switch is off and disabled, so nothing can be
// saved before it is known what it would change (UC-22).
function ApiTokensLoading() {
  const t = useT();
  const id = useId();
  return (
    <div className="flex flex-col gap-4" aria-busy="true">
      <span className="sr-only" role="status">
        {t("settings.apiTokens.loading")}
      </span>
      <div className="flex items-center gap-2 max-md:min-h-11">
        <Switch id={id} disabled />
        <Label htmlFor={id}>{t("settings.apiTokens.switch")}</Label>
      </div>
      <Skeleton className="h-5 w-full" />
      <Skeleton className="h-5 w-48" />
    </div>
  );
}

// ApiTokensCard is the "API tokens" card of Settings > General (anchor #api-tokens, D-11,
// D-17): the one switch that lets API tokens work or refuses every one of them. Reading
// needs settings.read and changing settings.write; the server checks both again. The
// switch always has a value, so the card has no empty state.
export function ApiTokensCard() {
  const t = useT();
  const settings = useQuery(apiTokenSettingsQuery);

  return (
    <Card id="api-tokens" className="max-w-xl scroll-mt-4">
      <CardHeader>
        <CardTitle>
          <h2>{t("settings.apiTokens.title")}</h2>
        </CardTitle>
        <CardDescription>{t("settings.apiTokens.description")}</CardDescription>
      </CardHeader>
      <CardContent>
        {settings.data ? (
          <ApiTokensBody settings={settings.data} />
        ) : settings.isError ? (
          <Alert variant="destructive">
            <AlertDescription className="flex flex-wrap items-center gap-3">
              <span>{t("settings.apiTokens.loadFailed")}</span>
              <Button
                type="button"
                variant="outline"
                size="sm"
                disabled={settings.isFetching}
                onClick={() => void settings.refetch()}
              >
                {t("settings.general.retry")}
              </Button>
            </AlertDescription>
          </Alert>
        ) : (
          <ApiTokensLoading />
        )}
      </CardContent>
    </Card>
  );
}
