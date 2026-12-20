// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { zodResolver } from "@hookform/resolvers/zod";
import { useQueryClient } from "@tanstack/react-query";
import { useRouter } from "@tanstack/react-router";
import { useRef, useState } from "react";
import { useForm } from "react-hook-form";

import { createServiceAccount, serviceAccountsQuery } from "@/api/service-accounts";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Field, FieldDescription, FieldError, FieldGroup, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { Spinner } from "@/components/ui/spinner";
import { Textarea } from "@/components/ui/textarea";
import { lowerAscii, MAX_USERNAME_LENGTH } from "@/features/setup/schemas";
import { useT } from "@/i18n/use-t";
import { toastSuccess } from "@/lib/toast";
import { z } from "@/lib/zod-config";

// The longest description the server accepts, counted in characters.
const MAX_DESCRIPTION = 200;

const KEY = {
  taken: "serviceAccounts.create.errors.taken",
  reserved: "serviceAccounts.create.errors.reserved",
  invalid: "serviceAccounts.create.errors.invalid",
  descriptionTooLong: "serviceAccounts.create.errors.descriptionTooLong",
  server: "users.create.errors.server",
  unreachable: "common.errors.unreachable",
} as const;

// describe names the helper and, while there is one, the error of a field.
function describe(id: string, helper: boolean, error: string | undefined): string | undefined {
  const ids = [helper ? `${id}-helper` : null, error ? `${id}-error` : null].filter(Boolean);
  return ids.length > 0 ? ids.join(" ") : undefined;
}

// Validation here is UX only: the server checks every field again and names the ones at fault.
// Messages are i18n keys, never literals. A name is judged by the rule of a username, because
// users and service accounts share one set of names.
const schema = z.object({
  name: z
    .string()
    .trim()
    .regex(new RegExp(`^[A-Za-z0-9._-]{3,${MAX_USERNAME_LENGTH}}$`), { error: KEY.invalid }),
  description: z
    .string()
    .trim()
    .refine((v) => [...v].length <= MAX_DESCRIPTION, { error: KEY.descriptionTooLong }),
});

type Values = z.input<typeof schema>;
type FieldName = keyof Values;

// 44px targets under 768px (D-64), the dense 32px size from there up.
const TOUCH_HEIGHT = "h-11 md:h-8";

interface FormProps {
  onDiscard: () => void;
  onCreated: () => void;
  onPendingChange: (pending: boolean) => void;
}

function CreateServiceAccountForm({ onDiscard, onCreated, onPendingChange }: FormProps) {
  const t = useT();
  const queryClient = useQueryClient();
  const router = useRouter();
  const [pending, setPending] = useState(false);
  const [formError, setFormError] = useState<string | null>(null);
  // A second click can land before the pending state has rendered.
  const submitting = useRef(false);

  const form = useForm<Values>({
    resolver: zodResolver(schema),
    defaultValues: { name: "", description: "" },
    mode: "onSubmit",
  });
  const errors = form.formState.errors;
  const errorOf = (field: FieldName) => {
    const message = errors[field]?.message;
    return typeof message === "string" ? t(message) : undefined;
  };

  function setBusy(busy: boolean) {
    submitting.current = busy;
    setPending(busy);
    onPendingChange(busy);
  }

  async function submit(values: Values) {
    if (submitting.current) return;
    setBusy(true);
    setFormError(null);
    try {
      const result = await createServiceAccount({
        name: lowerAscii(values.name.trim()),
        description: values.description.trim(),
      });
      switch (result.kind) {
        case "ok": {
          const { id, name } = result.account;
          void queryClient.invalidateQueries({ queryKey: serviceAccountsQuery.queryKey });
          toastSuccess(t("serviceAccounts.create.success", { name }));
          onCreated();
          // The page scrolls its Access card into view, so the next step is in front of them.
          void router.navigate({
            to: "/settings/access/service-accounts/$id",
            params: { id },
            hash: "access",
          });
          return;
        }
        case "taken":
          form.setError("name", { type: "server", message: KEY.taken });
          form.setFocus("name");
          return;
        case "reserved":
          form.setError("name", { type: "server", message: KEY.reserved });
          form.setFocus("name");
          return;
        case "invalid":
          form.setError("name", { type: "server", message: KEY.invalid });
          if (result.descriptionTooLong) {
            form.setError("description", { type: "server", message: KEY.descriptionTooLong });
          }
          form.setFocus("name");
          return;
        case "descriptionTooLong":
          form.setError("description", { type: "server", message: KEY.descriptionTooLong });
          form.setFocus("description");
          return;
        case "unreachable":
          setFormError(KEY.unreachable);
          return;
        default:
          setFormError(KEY.server);
      }
    } catch {
      setFormError(KEY.unreachable);
    } finally {
      setBusy(false);
    }
  }

  const name = form.register("name");
  const description = form.register("description");

  return (
    <form noValidate onSubmit={form.handleSubmit(submit)} className="flex flex-col gap-4">
      {formError ? (
        <Alert variant="destructive" role="alert">
          <AlertDescription className="break-words">{t(formError)}</AlertDescription>
        </Alert>
      ) : null}
      <fieldset disabled={pending} className="contents">
        <FieldGroup className="gap-4">
          <Field data-invalid={errorOf("name") ? true : undefined}>
            <FieldLabel htmlFor="create-service-account-name">
              {t("serviceAccounts.create.name.label")}
            </FieldLabel>
            <Input
              id="create-service-account-name"
              {...name}
              autoComplete="off"
              autoCapitalize="none"
              spellCheck={false}
              className="h-11 md:h-8"
              aria-invalid={Boolean(errorOf("name"))}
              aria-describedby={describe("create-service-account-name", true, errorOf("name"))}
            />
            <FieldDescription id="create-service-account-name-helper" className="break-words">
              {t("serviceAccounts.create.name.helper")}
            </FieldDescription>
            {errorOf("name") ? (
              <FieldError id="create-service-account-name-error">{errorOf("name")}</FieldError>
            ) : null}
          </Field>
          <Field data-invalid={errorOf("description") ? true : undefined}>
            <FieldLabel htmlFor="create-service-account-description">
              {t("serviceAccounts.create.description.label")}
            </FieldLabel>
            <Textarea
              id="create-service-account-description"
              {...description}
              rows={3}
              autoComplete="off"
              className="h-auto resize-none break-words"
              aria-invalid={Boolean(errorOf("description"))}
              aria-describedby={describe(
                "create-service-account-description",
                true,
                errorOf("description"),
              )}
            />
            <FieldDescription
              id="create-service-account-description-helper"
              className="break-words"
            >
              {t("serviceAccounts.create.description.helper")}
            </FieldDescription>
            {errorOf("description") ? (
              <FieldError id="create-service-account-description-error">
                {errorOf("description")}
              </FieldError>
            ) : null}
          </Field>
        </FieldGroup>
        <DialogFooter>
          <Button type="button" variant="outline" className={TOUCH_HEIGHT} onClick={onDiscard}>
            {t("serviceAccounts.create.discard")}
          </Button>
          <Button type="submit" className={TOUCH_HEIGHT}>
            {pending ? (
              <>
                <Spinner aria-hidden="true" />
                {t("serviceAccounts.create.pending")}
              </>
            ) : (
              t("serviceAccounts.create.submit")
            )}
          </Button>
        </DialogFooter>
      </fieldset>
    </form>
  );
}

interface CreateServiceAccountDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
}

// CreateServiceAccountDialog is "Create service account" (D-21): a name and a description. A
// service account cannot sign in, so there is no password and no invite link. On success the
// dialog closes and the app opens the new account's page at its Access card. The dialog cannot be
// dismissed while a request is in flight; closing it otherwise drops the draft.
export function CreateServiceAccountDialog({
  open,
  onOpenChange,
}: CreateServiceAccountDialogProps) {
  const t = useT();
  const [pending, setPending] = useState(false);

  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (pending) return;
        onOpenChange(next);
      }}
    >
      {/* The content scrolls inside the dialog on a small screen, so the footer stays reachable. */}
      <DialogContent showCloseButton={false} className="max-h-[calc(100dvh-2rem)] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>{t("serviceAccounts.create.title")}</DialogTitle>
          <DialogDescription className="break-words">
            {t("serviceAccounts.create.body")}
          </DialogDescription>
        </DialogHeader>
        <CreateServiceAccountForm
          onDiscard={() => onOpenChange(false)}
          onCreated={() => onOpenChange(false)}
          onPendingChange={setPending}
        />
      </DialogContent>
    </Dialog>
  );
}
