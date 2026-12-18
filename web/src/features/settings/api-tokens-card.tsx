// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { useId, useRef, useState } from "react";

import {
  type APITokenSettings,
  type APITokenWriteSettings,
  apiTokenSettingsQuery,
  apiTokenWritesSettingsQuery,
  updateApiTokenSettings,
  updateApiTokenWritesSettings,
} from "@/api/tokens";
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
import { Separator } from "@/components/ui/separator";
import { Skeleton } from "@/components/ui/skeleton";
import { Spinner } from "@/components/ui/spinner";
import { Switch } from "@/components/ui/switch";
import { LockedNote } from "@/features/https/locked-note";
import { useMe, usePermission } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";
import { toastSuccess } from "@/lib/toast";

// 44px targets under 768px (D-64), the dense 32px size from there up.
const TOUCH_HEIGHT = "h-11 md:h-8";

const HELPER_ID = "api-tokens-helper";
// The two lock lines of the Switch while TIERPLAN_API_TOKENS fixes it.
const LOCK_ID = "api-tokens-lock";

const WRITES_HELPER_ID = "api-token-writes-helper";
// The two lock lines of the Switch while TIERPLAN_API_TOKEN_WRITES fixes it.
const WRITES_LOCK_ID = "api-token-writes-lock";
// Shown while the API tokens switch is off, which makes this one moot.
const WRITES_NO_EFFECT_ID = "api-token-writes-no-effect";

function ApiTokensBody({ settings }: { settings: APITokenSettings }) {
  const t = useT();
  const switchId = useId();
  const labelId = useId();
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
          aria-describedby={locked ? `${HELPER_ID} ${LOCK_ID}` : HELPER_ID}
        />
        <Label id={labelId} htmlFor={switchId}>
          {t("settings.apiTokens.switch")}
        </Label>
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
    </fieldset>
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

// The write tokens section: the switch that lets read-write tokens write. It is built like the
// API tokens section above and shares nothing with it but the card: its own query, draft, lock,
// Save and confirmation, so a failure or a lock in one never touches the other (D-14).
function WriteTokensBody({
  settings,
  tokensOff,
}: {
  settings: APITokenWriteSettings;
  tokensOff: boolean;
}) {
  const t = useT();
  const switchId = useId();
  const labelId = useId();
  const queryClient = useQueryClient();
  const canWrite = usePermission("settings.write");
  const [draft, setDraft] = useState<boolean | undefined>();
  const [saving, setSaving] = useState(false);
  const [failure, setFailure] = useState<string | null>(null);
  const [confirmOpen, setConfirmOpen] = useState(false);
  // As in the API tokens section: confirming closes the dialog in the same click as the save
  // starts, and the close handler must not drop the draft then.
  const committing = useRef(false);

  // TIERPLAN_API_TOKEN_WRITES fixes the switch: it shows what the variable says, nothing can be
  // saved, and the lock names the API's variable and the value kept underneath. The server
  // answers every write while locked with 409, so the card never sends one.
  const lockVar = settings.locked ? settings.lockVar : undefined;
  const locked = settings.locked;
  const checked = locked ? settings.enabled : (draft ?? settings.storedEnabled);
  const dirty = !locked && checked !== settings.storedEnabled;

  async function commit(enabled: boolean) {
    if (!canWrite || locked || saving) return;
    committing.current = true;
    setSaving(true);
    setFailure(null);
    const result = await updateApiTokenWritesSettings(enabled);
    committing.current = false;
    setSaving(false);
    if (result.kind === "ok") {
      queryClient.setQueryData(apiTokenWritesSettingsQuery.queryKey, result.settings);
      void queryClient.invalidateQueries({ queryKey: ["settings", "api-token-writes"] });
      void queryClient.invalidateQueries({ queryKey: ["tokens", "mine"] });
      setDraft(undefined);
      toastSuccess(
        t(enabled ? "settings.apiTokens.writes.onDone" : "settings.apiTokens.writes.offDone"),
      );
      return;
    }
    if (result.kind === "locked") {
      // A variable now fixes the switch: the draft was never applied, so it goes, the setting is
      // read again and the section redraws locked. Nothing is told as a failure.
      setDraft(undefined);
      void queryClient.invalidateQueries({ queryKey: ["settings", "api-token-writes"] });
      return;
    }
    setFailure(
      result.kind === "unreachable" ? "common.errors.unreachable" : "common.mutationFailed",
    );
  }

  const submit = () => {
    if (!canWrite || locked || !dirty || saving) return;
    // Turning off makes every token that can write act as read-only: ask first. Turning on saves.
    if (!checked) setConfirmOpen(true);
    else void commit(true);
  };

  const described = [
    WRITES_HELPER_ID,
    tokensOff ? WRITES_NO_EFFECT_ID : null,
    locked ? WRITES_LOCK_ID : null,
  ]
    .filter(Boolean)
    .join(" ");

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
          aria-describedby={described}
        />
        <Label id={labelId} htmlFor={switchId}>
          {t("settings.apiTokens.writes.switch")}
        </Label>
      </div>
      <p id={WRITES_HELPER_ID} className="text-sm text-muted-foreground">
        {t("settings.apiTokens.writes.helper")}
      </p>
      {tokensOff ? (
        <p id={WRITES_NO_EFFECT_ID} className="text-xs text-muted-foreground">
          {t("settings.apiTokens.writes.noEffect")}
        </p>
      ) : null}
      {locked && lockVar ? (
        <LockedNote
          id={WRITES_LOCK_ID}
          lock={{ var: lockVar, stored: settings.storedEnabled ? "on" : "off" }}
        />
      ) : null}
      {dirty ? (
        <p className="text-xs text-muted-foreground">
          {t(checked ? "settings.apiTokens.writes.draftOn" : "settings.apiTokens.writes.draftOff")}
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
                {t("settings.apiTokens.writes.saving")}
              </>
            ) : (
              t("settings.apiTokens.writes.save")
            )}
          </Button>
        </div>
      ) : null}
      <AlertDialog
        open={confirmOpen}
        onOpenChange={(open) => {
          setConfirmOpen(open);
          // Cancel, Esc or a click outside: nothing is sent and the switch goes back. Confirming
          // keeps the draft until the save settles.
          if (!open && !committing.current) setDraft(undefined);
        }}
      >
        <AlertDialogContent className="sm:max-w-120">
          <AlertDialogHeader>
            <AlertDialogTitle>{t("settings.apiTokens.writes.confirm.title")}</AlertDialogTitle>
            <AlertDialogDescription>
              {t("settings.apiTokens.writes.confirm.body")}
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel className="max-md:h-11">
              {t("settings.apiTokens.writes.confirm.cancel")}
            </AlertDialogCancel>
            <AlertDialogAction className="max-md:h-11" onClick={() => void commit(false)}>
              {t("settings.apiTokens.writes.confirm.confirm")}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </fieldset>
  );
}

// While the write setting is not there yet: a disabled switch and two skeleton lines, in this
// section only (UC-41-30).
function WriteTokensLoading() {
  const t = useT();
  const id = useId();
  return (
    <div className="flex flex-col gap-4" aria-busy="true">
      <span className="sr-only" role="status">
        {t("settings.apiTokens.writes.loading")}
      </span>
      <div className="flex items-center gap-2 max-md:min-h-11">
        <Switch id={id} disabled />
        <Label htmlFor={id}>{t("settings.apiTokens.writes.switch")}</Label>
      </div>
      <Skeleton className="h-5 w-full" />
      <Skeleton className="h-5 w-48" />
    </div>
  );
}

function WriteTokensSection() {
  const t = useT();
  const writes = useQuery(apiTokenWritesSettingsQuery);
  // The saved effective value of the API tokens switch, not its draft. Until it is known there
  // is nothing to say about it.
  const tokens = useQuery(apiTokenSettingsQuery);
  const tokensOff = tokens.data ? !tokens.data.enabled : false;

  if (writes.data) return <WriteTokensBody settings={writes.data} tokensOff={tokensOff} />;
  if (writes.isError) {
    return (
      <Alert variant="destructive">
        <AlertDescription className="flex flex-wrap items-center gap-3">
          <span>{t("settings.apiTokens.writes.loadFailed")}</span>
          <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={writes.isFetching}
            onClick={() => void writes.refetch()}
          >
            {t("settings.general.retry")}
          </Button>
        </AlertDescription>
      </Alert>
    );
  }
  return <WriteTokensLoading />;
}

// ApiTokensCard is the "API tokens" card of Settings > General (anchor #api-tokens, D-11,
// D-17): the switch that lets API tokens work or refuses every one of them, and under it the
// one that lets read-write tokens write (D-14). Reading
// needs settings.read and changing settings.write; the server checks both again. The
// switch always has a value, so the card has no empty state.
export function ApiTokensCard() {
  const t = useT();
  const settings = useQuery(apiTokenSettingsQuery);
  const { data: me } = useMe();
  const canWrite = usePermission("settings.write");
  const canReview = usePermission("users.manage");

  return (
    <Card id="api-tokens" className="max-w-xl scroll-mt-4">
      <CardHeader>
        <CardTitle>
          <h2>{t("settings.apiTokens.title")}</h2>
        </CardTitle>
        <CardDescription>{t("settings.apiTokens.description")}</CardDescription>
      </CardHeader>
      <CardContent className="flex flex-col gap-4">
        {me && !canWrite ? (
          <p className="text-xs text-muted-foreground">{t("settings.general.readOnly")}</p>
        ) : null}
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
        <Separator />
        <WriteTokensSection />
        {/* The way to the list of every token. It stands apart from the two sections, outside both
            fieldsets, so it needs none of their data, never joins a draft or a Save, and shows
            with the card whether the settings load or not. */}
        {canReview ? (
          <>
            <Separator />
            <div className="flex flex-col gap-1">
              <p className="text-sm text-muted-foreground">{t("settings.apiTokens.adminLine")}</p>
              <Link
                to="/settings/access/tokens"
                className="text-sm text-accent-ink underline-offset-2 hover:underline max-md:inline-flex max-md:min-h-11 max-md:items-center"
              >
                {t("settings.apiTokens.adminLink")}
              </Link>
            </div>
          </>
        ) : null}
      </CardContent>
    </Card>
  );
}
