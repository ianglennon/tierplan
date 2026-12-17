// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { zodResolver } from "@hookform/resolvers/zod";
import { useMutation } from "@tanstack/react-query";
import { useEffect, useMemo, useRef, useState } from "react";
import { Controller, useForm } from "react-hook-form";

import type { RotateTokenInput, TokenInfo } from "@/api/tokens";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { DialogFooter } from "@/components/ui/dialog";
import { Field, FieldGroup, FieldLabel } from "@/components/ui/field";
import { Label } from "@/components/ui/label";
import { RadioGroup, RadioGroupItem } from "@/components/ui/radio-group";
import { Spinner } from "@/components/ui/spinner";
import { useT } from "@/i18n/use-t";
import { formatClock } from "@/lib/format";
import { z } from "@/lib/zod-config";
import { PasswordField } from "./password-field";
import { expiresAtOf, expiryRefine, expiryShape, TokenExpiryField } from "./token-expiry-field";
import { environmentsText } from "./token-scope-text";
import { selfTokenSource, type TokenSource } from "./token-source";

// 44px targets under 768px (D-64), the dense 32px size from there up.
const TOUCH_HEIGHT = "h-11 md:h-8";

// The old secret keeps working for this long after a rotation, unless the token expires first
// (D-11). The length is the server's constant and comes with the token list (overlapSeconds); this
// is used only until the list has loaded, so the form can never be more generous than the server.
const FALLBACK_OVERLAP_SECONDS = 60 * 60;

const KEY = {
  server: "tokens.rotate.errors.failed",
  unreachable: "common.errors.unreachable",
  passwordRequired: "shell.account.changePassword.errors.currentRequired",
  passwordIncorrect: "shell.account.changePassword.errors.currentIncorrect",
  rateLimited: "setup.errors.rateLimited",
  notFound: "tokens.rotate.errors.notFound",
  writesDisabled: "tokens.rotate.errors.writesDisabled",
  tokensDisabled: "tokens.rotate.errors.tokensDisabled",
  nameTaken: "tokens.rotate.errors.nameTaken",
} as const;

const OLD_SECRET = ["keep", "stop"] as const;
type OldSecret = (typeof OLD_SECRET)[number];

// Validation here is UX only: the server checks the date and the password again. Messages are
// i18n keys, never literals. The password is required only for a stored read-and-write token.
function schemaFor(write: boolean) {
  return z
    .object({
      oldSecret: z.enum(OLD_SECRET),
      // Read only while the token is read and write; never sent otherwise.
      currentPassword: z.string(),
      ...expiryShape,
    })
    .superRefine((value, ctx) => {
      expiryRefine(value, ctx);
      if (write && value.currentPassword === "") {
        ctx.addIssue({ code: "custom", path: ["currentPassword"], message: KEY.passwordRequired });
      }
    });
}

type Values = z.input<ReturnType<typeof schemaFor>>;

export interface RotatedToken {
  token: TokenInfo;
  // The new secret, once. The caller keeps it in component state and nowhere else.
  secret: string;
  // When the old secret stops working; absent when it stopped at once.
  previousUntil?: string;
}

interface TokenRotateFormProps {
  token: TokenInfo;
  // False while the server says write tokens are off: a read-and-write token can't be rotated.
  writesEnabled: boolean;
  // How long the old secret keeps working after a rotation, in seconds, as the server's token list
  // gives it. Absent until the list is loaded.
  overlapSeconds?: number;
  onRotated: (rotated: RotatedToken) => void;
  onDiscard: () => void;
  // The server's answer says the list is out of date (the token is gone, or a switch changed):
  // the dialog reads it again.
  onRefetch: () => void;
  onPendingChange: (pending: boolean) => void;
  // Where the token is rotated; the signed-in user's own by default. The layout, fields and
  // validation do not depend on it.
  source?: TokenSource;
}

// TokenRotateForm is the rotate view (D-10 to D-12): the token's name, access and environments as
// text, a new expiry, what happens to the old secret and, for a read-and-write token, the owner's
// password again. The new secret goes to onRotated and nowhere else.
export function TokenRotateForm({
  token,
  writesEnabled,
  overlapSeconds,
  onRotated,
  onDiscard,
  onRefetch,
  onPendingChange,
  source = selfTokenSource,
}: TokenRotateFormProps) {
  const t = useT();
  const copy = source.copy;
  const [formError, setFormError] = useState<{ key: string; count?: number } | null>(null);
  const inFlight = useRef(false);
  // The answer holds the new secret and the request holds the password. gcTime 0 and a reset
  // after every attempt, so the query cache never keeps either (T-41-57).
  const mutation = useMutation({
    mutationFn: (input: { body: RotateTokenInput }) => source.rotate(token.id, input.body),
    gcTime: 0,
  });

  const write = token.mode === "write";
  const schema = useMemo(() => schemaFor(write), [write]);
  const form = useForm<Values>({
    resolver: zodResolver(schema),
    defaultValues: { oldSecret: "keep", currentPassword: "", expiry: "d90", date: "" },
    mode: "onSubmit",
  });
  const errors = form.formState.errors;
  const errorOf = (name: keyof Values) => {
    const message = errors[name]?.message;
    return typeof message === "string" ? t(message) : undefined;
  };

  // Focus goes to the Expires trigger, the first control.
  useEffect(() => {
    document.getElementById("token-rotate-expires")?.focus();
  }, []);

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

  async function submit(values: Values) {
    if (inFlight.current) return;
    // A read-and-write token can't be rotated while writes are off: the server would answer 409.
    if (write && !writesEnabled) {
      setFormError({ key: KEY.writesDisabled });
      return;
    }
    setBusy(true);
    setFormError(null);
    try {
      const result = await mutation.mutateAsync({
        body: {
          expiresAt: expiresAtOf(values, new Date()),
          // An expired token has no overlap to offer, so the old secret is stopped at once.
          stopPrevious: token.expired || values.oldSecret === "stop",
          ...(write ? { currentPassword: values.currentPassword } : {}),
        },
      });
      switch (result.kind) {
        case "ok":
          clearPassword();
          mutation.reset();
          onRotated({
            token: result.token,
            secret: result.secret,
            ...(result.previousUntil ? { previousUntil: result.previousUntil } : {}),
          });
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
        case "notFound":
          setFormError({ key: KEY.notFound });
          onRefetch();
          return;
        case "writesDisabled":
          clearPassword();
          setFormError({ key: KEY.writesDisabled });
          onRefetch();
          return;
        case "tokensDisabled":
          clearPassword();
          setFormError({ key: KEY.tokensDisabled });
          onRefetch();
          return;
        case "nameTaken":
          setFormError({ key: KEY.nameTaken });
          onRefetch();
          return;
        case "limit":
          setFormError({ key: "limit", count: result.count });
          return;
        case "accountDisabled":
          clearPassword();
          setFormError({ key: "accountDisabled" });
          source.onAccountDisabled?.();
          return;
        case "accountGone":
          clearPassword();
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
  // Writes went off while the form was open: the same sentence, before any request is made.
  if (!formErrorText && write && !writesEnabled) formErrorText = t(KEY.writesDisabled);

  // The overlap ends at the old expiry when that comes first, never later (D-11).
  const expiryMs = token.expiresAt ? Date.parse(token.expiresAt) : Number.NaN;
  const overlapMs = (overlapSeconds ?? FALLBACK_OVERLAP_SECONDS) * 1000;
  const expiresWithinOverlap =
    !token.expired && !Number.isNaN(expiryMs) && expiryMs < Date.now() + overlapMs;
  const until = expiresWithinOverlap ? formatClock(token.expiresAt) : undefined;
  const keepKey = until ? "keepUntil" : "keep";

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
          <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1 text-sm">
            <dt className="text-xs font-semibold text-muted-foreground">
              {t("tokens.rotate.summaryName")}
            </dt>
            <dd className="min-w-0 break-words">{token.name}</dd>
            <dt className="text-xs font-semibold text-muted-foreground">
              {t("tokens.rotate.summaryAccess")}
            </dt>
            <dd>{t(token.mode === "write" ? "tokens.mode.write" : "tokens.mode.read")}</dd>
            <dt className="text-xs font-semibold text-muted-foreground">
              {t("tokens.rotate.summaryEnvironments")}
            </dt>
            <dd className="min-w-0 break-words">{environmentsText(token, t)}</dd>
          </dl>
          <TokenExpiryField
            idPrefix="token-rotate"
            control={form.control}
            register={form.register}
            pending={pending}
            dateError={errorOf("date")}
          />
          {token.expired ? (
            <p className="text-sm text-muted-foreground">{t("tokens.rotate.oldSecret.expired")}</p>
          ) : (
            <Field>
              <FieldLabel id="token-rotate-old-label">
                {t("tokens.rotate.oldSecret.label")}
              </FieldLabel>
              <Controller
                control={form.control}
                name="oldSecret"
                render={({ field }) => (
                  <RadioGroup
                    value={field.value}
                    onValueChange={(next) => field.onChange(next as OldSecret)}
                    aria-labelledby="token-rotate-old-label"
                    disabled={pending}
                    className="gap-2"
                  >
                    {OLD_SECRET.map((choice) => {
                      const itemId = `token-rotate-old-${choice}`;
                      const copy = choice === "keep" ? keepKey : "stop";
                      return (
                        <Label
                          key={choice}
                          htmlFor={itemId}
                          className="flex min-h-14 cursor-pointer items-start gap-3 rounded-lg border p-3 font-normal has-data-[state=checked]:bg-muted has-disabled:cursor-not-allowed has-disabled:opacity-60"
                        >
                          <RadioGroupItem
                            id={itemId}
                            value={choice}
                            disabled={pending}
                            aria-labelledby={`${itemId}-label`}
                            aria-describedby={`${itemId}-desc`}
                            className="mt-0.5"
                          />
                          <span className="flex min-w-0 flex-col gap-0.5">
                            <span id={`${itemId}-label`} className="text-sm font-semibold">
                              {t(`tokens.rotate.oldSecret.${copy}.label`, { time: until })}
                            </span>
                            <span
                              id={`${itemId}-desc`}
                              className="text-xs leading-snug text-muted-foreground"
                            >
                              {t(`tokens.rotate.oldSecret.${copy}.description`)}
                            </span>
                          </span>
                        </Label>
                      );
                    })}
                  </RadioGroup>
                )}
              />
            </Field>
          )}
          {write ? (
            <PasswordField
              id="token-rotate-password"
              name="currentPassword"
              label={copy?.passwordLabel ?? t("shell.account.changePassword.current.label")}
              helper={copy?.passwordHelpRotate ?? t("tokens.rotate.passwordHelper")}
              error={errorOf("currentPassword")}
              autoComplete="current-password"
              showLabel={t("shell.account.changePassword.show")}
              hideLabel={t("shell.account.changePassword.hide")}
              inputProps={password}
            />
          ) : null}
        </FieldGroup>
        <DialogFooter>
          <Button
            type="button"
            variant="outline"
            className={TOUCH_HEIGHT}
            disabled={pending}
            onClick={onDiscard}
          >
            {t("tokens.rotate.discard")}
          </Button>
          <Button type="submit" className={TOUCH_HEIGHT}>
            {pending ? (
              <>
                <Spinner aria-hidden="true" />
                {t("tokens.rotate.pending")}
              </>
            ) : (
              t("tokens.rotate.submit")
            )}
          </Button>
        </DialogFooter>
      </fieldset>
    </form>
  );
}
