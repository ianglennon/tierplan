// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { zodResolver } from "@hookform/resolvers/zod";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { useEffect, useRef, useState } from "react";
import { Controller, useForm, useWatch } from "react-hook-form";

import { createMyToken, myTokensQuery, type TokenInfo } from "@/api/tokens";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { DialogFooter } from "@/components/ui/dialog";
import { Field, FieldDescription, FieldError, FieldGroup, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { RadioGroup, RadioGroupItem } from "@/components/ui/radio-group";
import { Spinner } from "@/components/ui/spinner";
import { useT } from "@/i18n/use-t";
import { z } from "@/lib/zod-config";
import { PasswordField } from "./password-field";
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
  passwordRequired: "shell.account.changePassword.errors.currentRequired",
  passwordIncorrect: "shell.account.changePassword.errors.currentIncorrect",
  rateLimited: "setup.errors.rateLimited",
  writesDisabled: "tokens.create.writesDisabled",
} as const;

const MODES = ["read", "write"] as const;
type Mode = (typeof MODES)[number];

// Validation here is UX only: the server checks the name and the date again.
// Messages are i18n keys, never literals.
const schema = z
  .object({
    name: z
      .string()
      .trim()
      .min(1, { error: KEY.nameRequired })
      .max(NAME_MAX, { error: KEY.nameTooLong }),
    mode: z.enum(MODES),
    // Read only while mode is write; dropped from the request and from state otherwise.
    currentPassword: z.string(),
    ...expiryShape,
  })
  .superRefine((value, ctx) => {
    expiryRefine(value, ctx);
    if (value.mode === "write" && value.currentPassword === "") {
      ctx.addIssue({ code: "custom", path: ["currentPassword"], message: KEY.passwordRequired });
    }
  });

type Values = z.input<typeof schema>;

interface TokenCreateFormProps {
  // The token and its secret, once. The caller keeps the secret in component
  // state and nowhere else.
  onCreated: (token: TokenInfo, secret: string) => void;
  onCancel: () => void;
  // The server says API tokens are off: the dialog goes back to the list.
  onDisabled: () => void;
  onPendingChange: (pending: boolean) => void;
  // False while the server says write tokens are off: the write card is disabled and the choice
  // is Read-only (D-16).
  writesEnabled: boolean;
}

// TokenCreateForm is the create view (D-16): a name, the access (read-only, or read and write
// with the owner's password again), and an expiry. Environments are still fixed text, because
// every token sees every environment its owner can until the checklist lands.
export function TokenCreateForm({
  onCreated,
  onCancel,
  onDisabled,
  onPendingChange,
  writesEnabled,
}: TokenCreateFormProps) {
  const t = useT();
  const queryClient = useQueryClient();
  const [formError, setFormError] = useState<{ key: string; count?: number } | null>(null);
  const inFlight = useRef(false);
  // The create answer holds the secret and the request holds the password. gcTime 0 and a reset
  // after every attempt, so the query cache never keeps either (T-40-34, T-41-46).
  const mutation = useMutation({ mutationFn: createMyToken, gcTime: 0 });

  const form = useForm<Values>({
    resolver: zodResolver(schema),
    defaultValues: { name: "", mode: "read", currentPassword: "", expiry: "d90", date: "" },
    mode: "onSubmit",
  });
  const accessMode = useWatch({ control: form.control, name: "mode" });
  // Set when the create answers 409 api_writes_disabled, so the card is disabled before the
  // refetched list says so.
  const [writesRefused, setWritesRefused] = useState(false);
  const writesOff = !writesEnabled || writesRefused;
  // The list can say writes went off while the form is open: the choice follows.
  useEffect(() => {
    if (!writesOff) return;
    form.setValue("mode", "read");
    form.setValue("currentPassword", "");
  }, [writesOff, form]);
  const errors = form.formState.errors;
  const errorOf = (name: keyof Values) => {
    const message = errors[name]?.message;
    return typeof message === "string" ? t(message) : undefined;
  };

  function setBusy(busy: boolean) {
    inFlight.current = busy;
    onPendingChange(busy);
  }

  function clearPassword() {
    form.setValue("currentPassword", "");
  }

  // The password lives in the form and the request only: whatever is typed goes when the form goes.
  // biome-ignore lint/correctness/useExhaustiveDependencies: form is stable for the form's life
  useEffect(() => () => form.setValue("currentPassword", ""), []);

  // Choosing Read-only drops the password from state, so it can't go out with a read token.
  function chooseMode(next: Mode) {
    form.setValue("mode", next);
    if (next === "read") {
      clearPassword();
      form.clearErrors("currentPassword");
    }
  }

  async function submit(values: Values) {
    if (inFlight.current) return;
    setBusy(true);
    setFormError(null);
    try {
      const write = values.mode === "write" && !writesOff;
      const result = await mutation.mutateAsync({
        name: values.name.trim(),
        mode: write ? "write" : "read",
        ...(write ? { currentPassword: values.currentPassword } : {}),
        expiresAt: expiresAtOf(values, new Date()),
      });
      switch (result.kind) {
        case "ok":
          clearPassword();
          mutation.reset();
          onCreated(result.token, result.secret);
          return;
        case "wrongPassword":
          clearPassword();
          form.setError("currentPassword", { type: "server", message: KEY.passwordIncorrect });
          form.setFocus("currentPassword");
          return;
        case "rateLimited":
          clearPassword();
          setFormError({ key: KEY.rateLimited });
          return;
        case "writesDisabled":
          setWritesRefused(true);
          chooseMode("read");
          setFormError({ key: KEY.writesDisabled });
          // The list says the same once it is read again, and the dialog's switch with it.
          void queryClient.invalidateQueries({ queryKey: myTokensQuery.queryKey });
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
      // Whatever the answer, the request's variables (the password) go with it.
      mutation.reset();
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
  const password = form.register("currentPassword");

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
            <FieldLabel id="token-create-access-label">{t("tokens.create.accessGroup")}</FieldLabel>
            <Controller
              control={form.control}
              name="mode"
              render={({ field }) => (
                <RadioGroup
                  value={field.value}
                  onValueChange={(next) => chooseMode(next as Mode)}
                  aria-labelledby="token-create-access-label"
                  disabled={pending}
                  className="gap-2"
                >
                  {MODES.map((mode) => {
                    const itemId = `token-create-mode-${mode}`;
                    const blocked = mode === "write" && writesOff;
                    const labelKey = mode === "write" ? "modeWrite" : "modeRead";
                    const descriptionKey = blocked
                      ? "tokens.create.modeWrite.disabledDescription"
                      : `tokens.create.${labelKey}.description`;
                    return (
                      <Label
                        key={mode}
                        htmlFor={itemId}
                        className="flex min-h-14 cursor-pointer items-start gap-3 rounded-lg border p-3 font-normal has-data-[state=checked]:bg-muted has-disabled:cursor-not-allowed has-disabled:opacity-60"
                      >
                        <RadioGroupItem
                          id={itemId}
                          value={mode}
                          disabled={blocked || pending}
                          aria-labelledby={`${itemId}-label`}
                          aria-describedby={`${itemId}-desc`}
                          className="mt-0.5"
                        />
                        <span className="flex min-w-0 flex-col gap-0.5">
                          <span id={`${itemId}-label`} className="text-sm font-semibold">
                            {t(`tokens.create.${labelKey}.label`)}
                          </span>
                          <span
                            id={`${itemId}-desc`}
                            className="text-xs leading-snug text-muted-foreground"
                          >
                            {t(descriptionKey)}
                          </span>
                        </span>
                      </Label>
                    );
                  })}
                </RadioGroup>
              )}
            />
          </Field>
          <TokenExpiryField
            idPrefix="token-create"
            control={form.control}
            register={form.register}
            pending={pending}
            dateError={errorOf("date")}
          />
          {accessMode === "write" ? (
            <PasswordField
              id="token-create-password"
              name="currentPassword"
              label={t("shell.account.changePassword.current.label")}
              helper={t("tokens.create.passwordHelper")}
              error={errorOf("currentPassword")}
              autoComplete="current-password"
              showLabel={t("shell.account.changePassword.show")}
              hideLabel={t("shell.account.changePassword.hide")}
              inputProps={password}
            />
          ) : null}
          <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1 text-sm">
            <dt className="text-xs font-semibold text-muted-foreground">
              {t("tokens.create.environmentsLabel")}
            </dt>
            <dd>{t("tokens.create.environmentsValue")}</dd>
          </dl>
        </FieldGroup>
        <DialogFooter>
          <Button type="button" variant="outline" className={TOUCH_HEIGHT} onClick={onCancel}>
            {t("tokens.create.discard")}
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
