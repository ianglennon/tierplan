// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useRef } from "react";
import { type Control, Controller, type UseFormRegister, useWatch } from "react-hook-form";

import { Field, FieldDescription, FieldError, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useT } from "@/i18n/use-t";
import { z } from "@/lib/zod-config";

const DAY_MS = 24 * 60 * 60 * 1000;
// The server refuses an expiry more than 100 years ahead; the date input stops a year short of
// that, so the end of the last allowed local day never crosses the server's bound.
const MAX_YEARS_AHEAD = 99;

const KEY = {
  datePast: "tokens.create.datePast",
  dateFar: "tokens.create.dateFar",
} as const;

export const EXPIRY_CHOICES = ["d30", "d90", "d365", "custom", "never"] as const;
export type Expiry = (typeof EXPIRY_CHOICES)[number];

export const PRESET_DAYS: Partial<Record<Expiry, number>> = { d30: 30, d90: 90, d365: 365 };

// ExpiryValues is the part of a form this field owns: the choice and the custom date.
export interface ExpiryValues {
  expiry: Expiry;
  date: string;
}

// localDate is the YYYY-MM-DD of a moment in the browser's own zone, the format
// a date input holds and takes as min.
export function localDate(moment: Date): string {
  const month = String(moment.getMonth() + 1).padStart(2, "0");
  const day = String(moment.getDate()).padStart(2, "0");
  return `${moment.getFullYear()}-${month}-${day}`;
}

// maxDate is the last custom date the form offers: the date input's max, and the bound the
// schema checks.
export function maxDate(now: Date): string {
  return localDate(new Date(now.getFullYear() + MAX_YEARS_AHEAD, now.getMonth(), now.getDate()));
}

// expiryShape is the zod fragment a form spreads into its object schema.
export const expiryShape = {
  expiry: z.enum(EXPIRY_CHOICES),
  date: z.string(),
};

// expiryRefine adds the custom-date issues. Validation here is UX only: the server checks the
// date again. Messages are i18n keys, never literals.
export function expiryRefine(value: ExpiryValues, ctx: z.RefinementCtx): void {
  if (value.expiry !== "custom") return;
  // YYYY-MM-DD compares correctly as text, but only with a four-digit year: a date input
  // accepts years up to 275760, which a text compare would put before today.
  const now = new Date();
  if (value.date === "" || value.date < localDate(now)) {
    ctx.addIssue({ code: "custom", path: ["date"], message: KEY.datePast });
  } else if (!/^\d{4}-\d{2}-\d{2}$/.test(value.date) || value.date > maxDate(now)) {
    ctx.addIssue({ code: "custom", path: ["date"], message: KEY.dateFar });
  }
}

// expiresAtOf is the RFC 3339 moment the token stops working: a preset counts
// from now, a custom date is the end of that local day, Never is null.
export function expiresAtOf(values: ExpiryValues, now: Date): string | null {
  const days = PRESET_DAYS[values.expiry];
  if (days !== undefined) return new Date(now.getTime() + days * DAY_MS).toISOString();
  if (values.expiry === "never") return null;
  const [year, month, day] = values.date.split("-").map(Number);
  return new Date(year ?? 0, (month ?? 1) - 1, day ?? 1, 23, 59, 59, 999).toISOString();
}

interface TokenExpiryFieldProps<V extends ExpiryValues> {
  // The element ids are `${idPrefix}-expires`, `${idPrefix}-expires-helper`, `${idPrefix}-date`
  // and `${idPrefix}-date-error`, so create and rotate can sit on their own prefix.
  idPrefix: string;
  control: Control<V>;
  register: UseFormRegister<V>;
  pending: boolean;
  // The date's error, already translated, or undefined.
  dateError?: string;
}

// TokenExpiryField is the Expires Select, its helper and, for Custom date, the date input.
export function TokenExpiryField<V extends ExpiryValues>({
  idPrefix,
  control,
  register,
  pending,
  dateError,
}: TokenExpiryFieldProps<V>) {
  const t = useT();
  const dateRef = useRef<HTMLInputElement>(null);
  // The field's own view of the form: only the two values it owns.
  const own = control as unknown as Control<ExpiryValues>;
  const registerOwn = register as unknown as UseFormRegister<ExpiryValues>;
  const expiry = useWatch({ control: own, name: "expiry" });
  // Read at close time, after the choice has landed.
  const latest = useRef(expiry);
  latest.current = expiry;

  const expiresId = `${idPrefix}-expires`;
  const helperId = `${idPrefix}-expires-helper`;
  const dateId = `${idPrefix}-date`;
  const dateErrorId = `${idPrefix}-date-error`;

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

  const date = registerOwn("date");

  return (
    <>
      <Field>
        <FieldLabel htmlFor={expiresId}>{t("tokens.create.expiresLabel")}</FieldLabel>
        <Controller
          control={own}
          name="expiry"
          render={({ field }) => (
            <Select
              value={field.value}
              onValueChange={(next) => field.onChange(next)}
              disabled={pending}
            >
              <SelectTrigger
                id={expiresId}
                className="h-11 w-full md:h-8"
                aria-describedby={helperId}
              >
                <SelectValue />
              </SelectTrigger>
              <SelectContent
                onCloseAutoFocus={(event) => {
                  // Choosing Custom date moves focus to the date it reveals.
                  if (latest.current !== "custom") return;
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
        <FieldDescription id={helperId}>{expiryHelper}</FieldDescription>
      </Field>
      {expiry === "custom" ? (
        <Field data-invalid={dateError ? true : undefined}>
          <FieldLabel htmlFor={dateId}>{t("tokens.create.dateLabel")}</FieldLabel>
          <Input
            id={dateId}
            type="date"
            min={localDate(new Date())}
            max={maxDate(new Date())}
            {...date}
            ref={(node) => {
              date.ref(node);
              dateRef.current = node;
            }}
            aria-invalid={Boolean(dateError)}
            aria-describedby={dateError ? dateErrorId : undefined}
            className="max-md:h-11"
          />
          {dateError ? <FieldError id={dateErrorId}>{dateError}</FieldError> : null}
        </Field>
      ) : null}
    </>
  );
}
