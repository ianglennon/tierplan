// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { Fragment, useEffect, useRef, useState } from "react";

import { type ServiceAccountDetail, updateServiceAccount } from "@/api/service-accounts";
import { RelativeTime } from "@/components/relative-time";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { Field, FieldDescription, FieldError, FieldLabel } from "@/components/ui/field";
import { Spinner } from "@/components/ui/spinner";
import { Textarea } from "@/components/ui/textarea";
import { SettingsCard } from "@/features/environments/settings-card";
import { useT } from "@/i18n/use-t";
import { toastSuccess } from "@/lib/toast";

// The longest description the server accepts, counted in characters.
const MAX_DESCRIPTION = 200;

// 44px targets under 768px (D-64), the dense 32px size from there up.
const TOUCH_HEIGHT = "h-11 md:h-8";

// The creator as the Created row reads it: the username, then a muted "(deleted)" when that admin
// is gone.
function Creator({ account }: { account: ServiceAccountDetail }) {
  const t = useT();
  return (
    <span className="break-all">
      {account.createdBy}
      {account.createdByDeleted ? (
        <span className="text-muted-foreground"> {t("audit.deleted")}</span>
      ) : null}
    </span>
  );
}

// The "{{when}} by {{username}}" sentence has two parts that are components, so the translated
// sentence is cut at two markers and the parts are put back in between.
const WHEN = "%%when%%";
const WHO = "%%who%%";

function CreatedLine({ account }: { account: ServiceAccountDetail }) {
  const t = useT();
  const hasCreator = account.createdBy !== "";
  const sentence = hasCreator
    ? t("serviceAccounts.details.created.byCreator", { when: WHEN, username: WHO })
    : t("serviceAccounts.details.created.whenOnly", { when: WHEN });
  const parts = sentence.split(/(%%when%%|%%who%%)/);
  return (
    <>
      {parts.map((part, i) => {
        const key = `${i}:${part}`;
        if (part === WHEN) return <RelativeTime key={key} value={account.createdAt} />;
        if (part === WHO) return <Creator key={key} account={account} />;
        return <Fragment key={key}>{part}</Fragment>;
      })}
    </>
  );
}

interface ServiceAccountDetailsCardProps {
  account: ServiceAccountDetail;
  // Called with the account as the server now has it, or with nothing when the screen should
  // simply read it again.
  onChanged: (account?: ServiceAccountDetail) => void;
}

// ServiceAccountDetailsCard shows what a service account is: its name (which cannot change), that
// it cannot sign in, and when and by whom it was created. Below that is the one thing an admin may
// edit, the description. A save carries the updatedAt it was based on: if the account changed
// since, the server refuses it and the card says so (T-42-52). Save stays unavailable until the
// text differs from what is saved.
export function ServiceAccountDetailsCard({ account, onChanged }: ServiceAccountDetailsCardProps) {
  const t = useT();
  const saved = account.description ?? "";
  const [text, setText] = useState(saved);
  const [pending, setPending] = useState(false);
  const [tooLong, setTooLong] = useState(false);
  const [stale, setStale] = useState(false);
  const [formError, setFormError] = useState<string | null>(null);
  // A second click can land before the pending state has rendered.
  const inFlight = useRef(false);

  // When the account is read again, the field follows the saved value unless the admin has typed
  // something of their own: that is what they mean to save.
  const lastSaved = useRef(saved);
  useEffect(() => {
    const before = lastSaved.current;
    lastSaved.current = saved;
    if (before !== saved)
      setText((current) => (current.trim() === before.trim() ? saved : current));
  }, [saved]);

  const dirty = text.trim() !== saved.trim();

  async function submit(event: React.FormEvent) {
    event.preventDefault();
    if (!dirty || inFlight.current) return;
    const description = text.trim();
    if ([...description].length > MAX_DESCRIPTION) {
      setTooLong(true);
      return;
    }
    inFlight.current = true;
    setPending(true);
    setTooLong(false);
    setStale(false);
    setFormError(null);
    try {
      const result = await updateServiceAccount(account.id, {
        description,
        updatedAt: account.updatedAt,
      });
      switch (result.kind) {
        case "ok":
          toastSuccess(t("serviceAccounts.details.saved"));
          setText(result.account.description ?? "");
          onChanged(result.account);
          return;
        case "stale":
          setStale(true);
          // Read the account again, so the next try is based on what it is now.
          onChanged();
          return;
        case "descriptionTooLong":
          setTooLong(true);
          return;
        case "gone":
          setFormError(t("serviceAccounts.tokens.accountGone", { name: account.name }));
          onChanged();
          return;
        default:
          setFormError(t("serviceAccounts.details.errors.failed"));
      }
    } finally {
      inFlight.current = false;
      setPending(false);
    }
  }

  return (
    <SettingsCard title={t("serviceAccounts.page.cards.details")} id="details">
      <dl className="grid grid-cols-[auto_minmax(0,1fr)] gap-x-6 gap-y-3 text-sm">
        <dt className="text-muted-foreground">{t("serviceAccounts.details.name.label")}</dt>
        <dd className="flex min-w-0 flex-col">
          <span className="font-medium break-all">{account.name}</span>
          <span className="text-xs text-muted-foreground">
            {t("serviceAccounts.details.name.caption")}
          </span>
        </dd>
        <dt className="text-muted-foreground">{t("serviceAccounts.details.signIn.label")}</dt>
        <dd>{t("serviceAccounts.details.signIn.value")}</dd>
        <dt className="text-muted-foreground">{t("serviceAccounts.details.created.label")}</dt>
        <dd className="min-w-0">
          <CreatedLine account={account} />
        </dd>
      </dl>
      <form noValidate onSubmit={(e) => void submit(e)} className="flex flex-col gap-4">
        {stale ? (
          <Alert variant="destructive" role="alert">
            <AlertDescription>{t("userpage.errors.stale")}</AlertDescription>
          </Alert>
        ) : null}
        {formError ? (
          <Alert variant="destructive" role="alert">
            <AlertDescription className="break-words">{formError}</AlertDescription>
          </Alert>
        ) : null}
        {saved === "" ? (
          <p className="text-sm text-muted-foreground">
            {t("serviceAccounts.details.noDescription")}
          </p>
        ) : null}
        <Field data-invalid={tooLong ? true : undefined}>
          <FieldLabel htmlFor="service-account-description">
            {t("serviceAccounts.details.description.label")}
          </FieldLabel>
          <Textarea
            id="service-account-description"
            value={text}
            onChange={(e) => setText(e.target.value)}
            rows={3}
            autoComplete="off"
            className="h-auto resize-none break-words"
            aria-invalid={tooLong}
            aria-describedby={
              tooLong
                ? "service-account-description-helper service-account-description-error"
                : "service-account-description-helper"
            }
          />
          <FieldDescription id="service-account-description-helper">
            {t("serviceAccounts.details.description.helper")}
          </FieldDescription>
          {tooLong ? (
            <FieldError id="service-account-description-error">
              {t("serviceAccounts.details.errors.tooLong")}
            </FieldError>
          ) : null}
        </Field>
        <div>
          <Button
            type="submit"
            variant="outline"
            aria-disabled={!dirty || pending}
            className={`${TOUCH_HEIGHT} max-md:w-full aria-disabled:cursor-not-allowed aria-disabled:opacity-50`}
          >
            {pending ? (
              <>
                <Spinner aria-hidden="true" />
                {t("serviceAccounts.details.saving")}
              </>
            ) : (
              t("serviceAccounts.details.save")
            )}
          </Button>
        </div>
      </form>
    </SettingsCard>
  );
}
