// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { zodResolver } from "@hookform/resolvers/zod";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useRef, useState } from "react";
import { Controller, type FieldErrors, useForm, useWatch } from "react-hook-form";

import type { TokenInfo } from "@/api/tokens";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { DialogFooter } from "@/components/ui/dialog";
import { Field, FieldDescription, FieldError, FieldGroup, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { RadioGroup, RadioGroupItem } from "@/components/ui/radio-group";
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
import { PasswordField } from "./password-field";
import { TokenEnvPicker } from "./token-env-picker";
import { expiresAtOf, expiryRefine, expiryShape, TokenExpiryField } from "./token-expiry-field";
import { selfTokenSource, type TokenSource } from "./token-source";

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
  envRequired: "tokens.create.checklist.required",
  envNotFound: "tokens.create.checklist.notFound",
} as const;

const MODES = ["read", "write"] as const;
type Mode = (typeof MODES)[number];

const ENV_SCOPES = ["all", "listed"] as const;
type EnvScope = (typeof ENV_SCOPES)[number];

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
    // Kept while All environments is chosen, so choosing Chosen again finds the ticks; only
    // sent with envScope listed.
    envScope: z.enum(ENV_SCOPES),
    envIds: z.array(z.string()),
    ...expiryShape,
  })
  .superRefine((value, ctx) => {
    expiryRefine(value, ctx);
    if (value.mode === "write" && value.currentPassword === "") {
      ctx.addIssue({ code: "custom", path: ["currentPassword"], message: KEY.passwordRequired });
    }
    if (value.envScope === "listed" && value.envIds.length === 0) {
      ctx.addIssue({ code: "custom", path: ["envIds"], message: KEY.envRequired });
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
  // Where the token is made and which environments it can be limited to; the signed-in user's own
  // by default. The layout, fields and validation do not depend on it.
  source?: TokenSource;
}

// TokenCreateForm is the create view (D-16): a name, the access (read-only, or read and write
// with the owner's password again), the environments (all of them, or a checklist) and an expiry.
export function TokenCreateForm({
  onCreated,
  onCancel,
  onDisabled,
  onPendingChange,
  writesEnabled,
  source = selfTokenSource,
}: TokenCreateFormProps) {
  const t = useT();
  const copy = source.copy;
  const queryClient = useQueryClient();
  const [formError, setFormError] = useState<{ key: string; count?: number } | null>(null);
  const inFlight = useRef(false);
  // The create answer holds the secret and the request holds the password. gcTime 0 and a reset
  // after every attempt, so the query cache never keeps either (T-40-34, T-41-46).
  const mutation = useMutation({ mutationFn: source.create, gcTime: 0 });

  const form = useForm<Values>({
    resolver: zodResolver(schema),
    defaultValues: {
      name: "",
      mode: "read",
      currentPassword: "",
      envScope: "all",
      envIds: [],
      expiry: "d90",
      date: "",
    },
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
  const envScope = useWatch({ control: form.control, name: "envScope" });
  const envIds = useWatch({ control: form.control, name: "envIds" });
  // Read at close time of the scope Select, after the choice has landed.
  const latestScope = useRef(envScope);
  latestScope.current = envScope;
  const firstEnvRef = useRef<HTMLButtonElement>(null);
  const envGroupRef = useRef<HTMLDivElement>(null);
  // The environments the owner can see now: the picker reads the same query. With none, there is
  // nothing to choose and the form stays on All environments.
  const environments = useQuery(source.environmentsQuery);
  const noEnvironments = environments.isSuccess && (environments.data.items ?? []).length === 0;
  useEffect(() => {
    if (noEnvironments) form.setValue("envScope", "all");
  }, [noEnvironments, form]);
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

  function chooseScope(next: EnvScope) {
    form.setValue("envScope", next);
    if (next === "all") form.clearErrors("envIds");
  }

  // The checklist's first checkbox, or the box itself when the list has none to focus.
  function focusChecklist() {
    (firstEnvRef.current ?? envGroupRef.current)?.focus();
  }

  // Fields above the checklist keep the focus the resolver gave them; the checklist is next.
  function invalid(failed: FieldErrors<Values>) {
    if (failed.envIds && !failed.name) focusChecklist();
  }

  async function submit(values: Values) {
    if (inFlight.current) return;
    setBusy(true);
    setFormError(null);
    // A list that failed to load says nothing to choose from: Chosen environments is blocked.
    if (values.envScope === "listed" && environments.isError) {
      form.setError("envIds", { type: "validate", message: KEY.envRequired });
      focusChecklist();
      setBusy(false);
      return;
    }
    try {
      const write = values.mode === "write" && !writesOff;
      const result = await mutation.mutateAsync({
        name: values.name.trim(),
        mode: write ? "write" : "read",
        ...(write ? { currentPassword: values.currentPassword } : {}),
        envScope: values.envScope,
        ...(values.envScope === "listed" ? { envIds: values.envIds } : {}),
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
          void queryClient.invalidateQueries({ queryKey: source.listQuery.queryKey });
          return;
        case "envNotFound":
          form.setError("envIds", { type: "server", message: KEY.envNotFound });
          // Read again: the ticks for environments that are gone drop when the answer lands.
          void queryClient.invalidateQueries({ queryKey: source.environmentsQuery.queryKey });
          envGroupRef.current?.focus();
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
        case "accountDisabled":
          setFormError({ key: "accountDisabled" });
          source.onAccountDisabled?.();
          return;
        case "accountGone":
          setFormError({ key: "accountGone" });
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
    } else if (formError.key === "accountDisabled") {
      formErrorText = copy?.accountDisabled ?? t(KEY.server);
    } else if (formError.key === "accountGone") {
      formErrorText = copy?.accountGone ?? t(KEY.server);
    } else {
      formErrorText = t(formError.key);
    }
  }

  const name = form.register("name");
  const password = form.register("currentPassword");

  return (
    <form noValidate onSubmit={form.handleSubmit(submit, invalid)} className="flex flex-col gap-4">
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
                    const override =
                      mode === "write" ? copy?.writeDescription : copy?.readDescription;
                    const descriptionText = blocked
                      ? t("tokens.create.modeWrite.disabledDescription")
                      : (override ?? t(`tokens.create.${labelKey}.description`));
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
                            {descriptionText}
                          </span>
                        </span>
                      </Label>
                    );
                  })}
                </RadioGroup>
              )}
            />
          </Field>
          <Field data-invalid={errorOf("envIds") ? true : undefined}>
            <FieldLabel htmlFor="token-create-env-scope">
              {t("tokens.create.environments.label")}
            </FieldLabel>
            <Controller
              control={form.control}
              name="envScope"
              render={({ field }) => (
                <Select
                  value={field.value}
                  onValueChange={(next) => chooseScope(next as EnvScope)}
                  disabled={pending}
                >
                  <SelectTrigger
                    id="token-create-env-scope"
                    className="h-11 w-full md:h-8"
                    aria-describedby="token-create-env-scope-helper"
                  >
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent
                    onCloseAutoFocus={(event) => {
                      // Choosing Chosen environments moves focus to the checklist it reveals.
                      if (latestScope.current !== "listed") return;
                      event.preventDefault();
                      focusChecklist();
                    }}
                  >
                    <SelectItem value="all">{t("tokens.create.environments.all")}</SelectItem>
                    <SelectItem value="listed" disabled={noEnvironments}>
                      {t("tokens.create.environments.chosen")}
                    </SelectItem>
                  </SelectContent>
                </Select>
              )}
            />
            <FieldDescription id="token-create-env-scope-helper">
              {noEnvironments
                ? (copy?.envNoneVisible ?? t("tokens.create.environments.helperNone"))
                : envScope === "listed"
                  ? t("tokens.create.environments.helperChosen")
                  : (copy?.envAll ?? t("tokens.create.environments.helperAll"))}
            </FieldDescription>
            {envScope === "listed" ? (
              <TokenEnvPicker
                value={envIds}
                onChange={(ids) => {
                  form.setValue("envIds", ids);
                  form.clearErrors("envIds");
                }}
                onDrop={(ids) => form.setValue("envIds", ids)}
                error={errorOf("envIds")}
                disabled={pending}
                firstRef={firstEnvRef}
                groupRef={envGroupRef}
                source={source}
              />
            ) : null}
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
              label={copy?.passwordLabel ?? t("shell.account.changePassword.current.label")}
              helper={copy?.passwordHelpCreate ?? t("tokens.create.passwordHelper")}
              error={errorOf("currentPassword")}
              autoComplete="current-password"
              showLabel={t("shell.account.changePassword.show")}
              hideLabel={t("shell.account.changePassword.hide")}
              inputProps={password}
            />
          ) : null}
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
