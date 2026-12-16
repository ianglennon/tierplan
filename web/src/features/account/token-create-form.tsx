// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { zodResolver } from "@hookform/resolvers/zod";
import { useMutation } from "@tanstack/react-query";
import { useRef, useState } from "react";
import { useForm } from "react-hook-form";

import { createMyToken, type TokenInfo } from "@/api/tokens";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { DialogFooter } from "@/components/ui/dialog";
import { Field, FieldDescription, FieldError, FieldGroup, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { Spinner } from "@/components/ui/spinner";
import { useT } from "@/i18n/use-t";
import { z } from "@/lib/zod-config";
import { expiresAtOf, expiryRefine, expiryShape, TokenExpiryField } from "./token-expiry-field";

// 44px targets under 768px (D-64), the dense 32px size from there up.
const TOUCH_HEIGHT = "h-11 md:h-8";

const NAME_MAX = 64;

const KEY = {
  nameRequired: "tokens.create.nameRequired",
  nameTooLong: "tokens.create.nameTooLong",
  nameTaken: "tokens.create.nameTaken",
  server: "common.mutationFailed",
  unreachable: "common.errors.unreachable",
  disabled: "tokens.create.disabled",
} as const;

// Validation here is UX only: the server checks the name and the date again.
// Messages are i18n keys, never literals.
const schema = z
  .object({
    name: z
      .string()
      .trim()
      .min(1, { error: KEY.nameRequired })
      .max(NAME_MAX, { error: KEY.nameTooLong }),
    ...expiryShape,
  })
  .superRefine(expiryRefine);

type Values = z.input<typeof schema>;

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
          <TokenExpiryField
            idPrefix="token-create"
            control={form.control}
            register={form.register}
            pending={pending}
            dateError={errorOf("date")}
          />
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
