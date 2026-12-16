// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { zodResolver } from "@hookform/resolvers/zod";
import { useMutation } from "@tanstack/react-query";
import { useRef, useState } from "react";
import { Controller, useForm } from "react-hook-form";

import { createMyToken, type TokenInfo } from "@/api/tokens";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { DialogFooter } from "@/components/ui/dialog";
import { Field, FieldDescription, FieldError, FieldGroup, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Spinner } from "@/components/ui/spinner";
import { useT } from "@/i18n/use-t";
import { z } from "@/lib/zod-config";

// 44px targets under 768px (D-64), the dense 32px size from there up.
const TOUCH_HEIGHT = "h-11 md:h-8";

const NAME_MAX = 64;
const DAY_MS = 24 * 60 * 60 * 1000;
// The server refuses an expiry more than 100 years ahead; the date input stops a year short of
// that, so the end of the last allowed local day never crosses the server's bound.
const MAX_YEARS_AHEAD = 99;

const KEY = {
  nameRequired: "tokens.create.nameRequired",
  nameTooLong: "tokens.create.nameTooLong",
  nameTaken: "tokens.create.nameTaken",
  datePast: "tokens.create.datePast",
  dateFar: "tokens.create.dateFar",
  server: "common.mutationFailed",
  unreachable: "common.errors.unreachable",
  disabled: "tokens.create.disabled",
} as const;

const EXPIRY_CHOICES = ["d30", "d90", "d365", "custom", "never"] as const;
type Expiry = (typeof EXPIRY_CHOICES)[number];

const PRESET_DAYS: Partial<Record<Expiry, number>> = { d30: 30, d90: 90, d365: 365 };

// localDate is the YYYY-MM-DD of a moment in the browser's own zone, the format
// a date input holds and takes as min.
function localDate(moment: Date): string {
  const month = String(moment.getMonth() + 1).padStart(2, "0");
  const day = String(moment.getDate()).padStart(2, "0");
  return `${moment.getFullYear()}-${month}-${day}`;
}

// maxDate is the last custom date the form offers: the date input's max, and the bound the
// schema checks.
function maxDate(now: Date): string {
  return localDate(new Date(now.getFullYear() + MAX_YEARS_AHEAD, now.getMonth(), now.getDate()));
}

// Validation here is UX only: the server checks the name and the date again.
// Messages are i18n keys, never literals.
const schema = z
  .object({
    name: z
      .string()
      .trim()
      .min(1, { error: KEY.nameRequired })
      .max(NAME_MAX, { error: KEY.nameTooLong }),
    expiry: z.enum(EXPIRY_CHOICES),
    date: z.string(),
  })
  .superRefine((value, ctx) => {
    if (value.expiry !== "custom") return;
    // YYYY-MM-DD compares correctly as text, but only with a four-digit year: a date input
    // accepts years up to 275760, which a text compare would put before today.
    const now = new Date();
    if (value.date === "" || value.date < localDate(now)) {
      ctx.addIssue({ code: "custom", path: ["date"], message: KEY.datePast });
    } else if (!/^\d{4}-\d{2}-\d{2}$/.test(value.date) || value.date > maxDate(now)) {
      ctx.addIssue({ code: "custom", path: ["date"], message: KEY.dateFar });
    }
  });

type Values = z.input<typeof schema>;

// expiresAtOf is the RFC 3339 moment the token stops working: a preset counts
// from now, a custom date is the end of that local day, Never is null.
function expiresAtOf(values: Values, now: Date): string | null {
  const days = PRESET_DAYS[values.expiry];
  if (days !== undefined) return new Date(now.getTime() + days * DAY_MS).toISOString();
  if (values.expiry === "never") return null;
  const [year, month, day] = values.date.split("-").map(Number);
  return new Date(year ?? 0, (month ?? 1) - 1, day ?? 1, 23, 59, 59, 999).toISOString();
}

interface TokenCreateFormProps {
  // The token and its secret, once. The caller keeps the secret in component
  // state and nowhere else.
  onCreated: (token: TokenInfo, secret: string) => void;
  onCancel: () => void;
  // The server says API tokens are off: the dialog goes back to the list.
  onDisabled: () => void;
  onPendingChange: (pending: boolean) => void;
}

// TokenCreateForm is the create view (D-16): a name and an expiry. Access and
// Environments are fixed text, because every token is read-only and sees every
// environment its owner can.
export function TokenCreateForm({
  onCreated,
  onCancel,
  onDisabled,
  onPendingChange,
}: TokenCreateFormProps) {
  const t = useT();
  const [formError, setFormError] = useState<{ key: string; count?: number } | null>(null);
  const inFlight = useRef(false);
  const dateRef = useRef<HTMLInputElement>(null);
  // gcTime 0 and a reset right after success: the response holds the secret,
  // and the query cache must never keep it (T-40-34).
  const mutation = useMutation({ mutationFn: createMyToken, gcTime: 0 });

  const form = useForm<Values>({
    resolver: zodResolver(schema),
    defaultValues: { name: "", expiry: "d90", date: "" },
    mode: "onSubmit",
  });
  const errors = form.formState.errors;
  const errorOf = (name: keyof Values) => {
    const message = errors[name]?.message;
    return typeof message === "string" ? t(message) : undefined;
  };
  const expiry = form.watch("expiry");

  function setBusy(busy: boolean) {
    inFlight.current = busy;
    onPendingChange(busy);
  }

  async function submit(values: Values) {
    if (inFlight.current) return;
    setBusy(true);
    setFormError(null);
    try {
      const result = await mutation.mutateAsync({
        name: values.name.trim(),
        expiresAt: expiresAtOf(values, new Date()),
      });
      switch (result.kind) {
        case "ok":
          mutation.reset();
          onCreated(result.token, result.secret);
          return;
        case "nameTaken":
          form.setError("name", { type: "server", message: KEY.nameTaken });
          form.setFocus("name");
          return;
        case "limit":
          setFormError({ key: "limit", count: result.count });
          return;
        case "disabled":
          onDisabled();
          return;
        case "unreachable":
          setFormError({ key: KEY.unreachable });
          return;
        default:
          setFormError({ key: KEY.server });
      }
    } catch {
      setFormError({ key: KEY.unreachable });
    } finally {
      setBusy(false);
    }
  }

  const pending = mutation.isPending;
  const today = localDate(new Date());

  let expiryHelper: string;
  if (expiry === "custom") {
    expiryHelper = t("tokens.create.dateHelper");
  } else if (expiry === "never") {
    expiryHelper = t("tokens.create.expiresNever");
  } else {
    const days = PRESET_DAYS[expiry] ?? 0;
    const date = new Date(Date.now() + days * DAY_MS).toLocaleDateString();
    expiryHelper = t("tokens.create.expiresOn", { date });
  }

  let formErrorText: string | null = null;
  if (formError) {
    if (formError.key === "limit") {
      formErrorText =
        formError.count === undefined
          ? t("tokens.create.limitUnknown")
          : t("tokens.create.limit", { count: formError.count });
    } else {
      formErrorText = t(formError.key);
    }
  }

  const name = form.register("name");
  const date = form.register("date");

  return (
    <form noValidate onSubmit={form.handleSubmit(submit)} className="flex flex-col gap-4">
      {formErrorText ? (
        <Alert variant="destructive" role="alert">
          <AlertDescription>{formErrorText}</AlertDescription>
        </Alert>
      ) : null}
      <fieldset disabled={pending} className="contents">
        <FieldGroup className="gap-4">
          <Field data-invalid={errorOf("name") ? true : undefined}>
            <FieldLabel htmlFor="token-create-name">{t("tokens.create.nameLabel")}</FieldLabel>
            <Input
              id="token-create-name"
              {...name}
              maxLength={NAME_MAX}
              autoComplete="off"
              autoFocus
              placeholder={t("tokens.create.namePlaceholder")}
              aria-invalid={Boolean(errorOf("name"))}
              aria-describedby={
                errorOf("name")
                  ? "token-create-name-helper token-create-name-error"
                  : "token-create-name-helper"
              }
              className="max-md:h-11"
            />
            <FieldDescription id="token-create-name-helper">
              {t("tokens.create.nameHelper")}
            </FieldDescription>
            {errorOf("name") ? (
              <FieldError id="token-create-name-error">{errorOf("name")}</FieldError>
            ) : null}
          </Field>
          <Field>
            <FieldLabel htmlFor="token-create-expires">
              {t("tokens.create.expiresLabel")}
            </FieldLabel>
            <Controller
              control={form.control}
              name="expiry"
              render={({ field }) => (
                <Select
                  value={field.value}
                  onValueChange={(next) => field.onChange(next)}
                  disabled={pending}
                >
                  <SelectTrigger
                    id="token-create-expires"
                    className="h-11 w-full md:h-8"
                    aria-describedby="token-create-expires-helper"
                  >
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent
                    onCloseAutoFocus={(event) => {
                      // Choosing Custom date moves focus to the date it reveals.
                      if (form.getValues("expiry") !== "custom") return;
                      event.preventDefault();
                      dateRef.current?.focus();
                    }}
                  >
                    {EXPIRY_CHOICES.map((choice) => (
                      <SelectItem key={choice} value={choice}>
                        {t(`tokens.create.expiresOptions.${choice}`)}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              )}
            />
            <FieldDescription id="token-create-expires-helper">{expiryHelper}</FieldDescription>
          </Field>
          {expiry === "custom" ? (
            <Field data-invalid={errorOf("date") ? true : undefined}>
              <FieldLabel htmlFor="token-create-date">{t("tokens.create.dateLabel")}</FieldLabel>
              <Input
                id="token-create-date"
                type="date"
                min={today}
                max={maxDate(new Date())}
                {...date}
                ref={(node) => {
                  date.ref(node);
                  dateRef.current = node;
                }}
                aria-invalid={Boolean(errorOf("date"))}
                aria-describedby={errorOf("date") ? "token-create-date-error" : undefined}
                className="max-md:h-11"
              />
              {errorOf("date") ? (
                <FieldError id="token-create-date-error">{errorOf("date")}</FieldError>
              ) : null}
            </Field>
          ) : null}
          <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1 text-sm">
            <dt className="text-xs font-semibold text-muted-foreground">
              {t("tokens.create.accessLabel")}
            </dt>
            <dd>{t("tokens.create.accessValue")}</dd>
            <dt className="text-xs font-semibold text-muted-foreground">
              {t("tokens.create.environmentsLabel")}
            </dt>
            <dd>{t("tokens.create.environmentsValue")}</dd>
          </dl>
          <FieldDescription>{t("tokens.create.accessHelper")}</FieldDescription>
        </FieldGroup>
        <DialogFooter>
          <Button type="button" variant="outline" className={TOUCH_HEIGHT} onClick={onCancel}>
            {t("tokens.create.cancel")}
          </Button>
          <Button type="submit" className={TOUCH_HEIGHT}>
            {pending ? (
              <>
                <Spinner aria-hidden="true" />
                {t("tokens.create.pending")}
              </>
            ) : (
              t("tokens.create.submit")
            )}
          </Button>
        </DialogFooter>
      </fieldset>
    </form>
  );
}
