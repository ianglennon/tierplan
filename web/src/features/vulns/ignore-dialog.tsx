// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { zodResolver } from "@hookform/resolvers/zod";
import { useId, useRef, useState } from "react";
import { useForm } from "react-hook-form";

import {
  IGNORE_CATEGORIES,
  type IgnoreCategory,
  useCreateVulnIgnore,
  type VulnIgnoreCreate,
} from "@/api/vuln-ignores";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import {
  Field,
  FieldDescription,
  FieldError,
  FieldLabel,
  FieldLegend,
  FieldSet,
} from "@/components/ui/field";
import { Label } from "@/components/ui/label";
import { RadioGroup, RadioGroupItem } from "@/components/ui/radio-group";
import { Spinner } from "@/components/ui/spinner";
import { Textarea } from "@/components/ui/textarea";
import { useEnvName } from "@/features/resources/use-env-name";
import { useNeeds } from "@/hooks/use-needs";
import { useT } from "@/i18n/use-t";
import { z } from "@/lib/zod-config";

// The longest a reason may be, as the server's own limit (1 to 500 characters).
export const REASON_MAX = 500;

const DAY_MS = 24 * 60 * 60 * 1000;

// 44px targets under 768px (D-64), the dense 32px size from there up.
const TOUCH_HEIGHT = "h-11 md:h-8";

const CATEGORY_KEY: Record<IgnoreCategory, string> = {
  not_affected: "notAffected",
  accepted_risk: "acceptedRisk",
  mitigated: "mitigated",
};

// The finding an ignore is made from: the row's vulnerability, package, image repository and
// environment.
export interface IgnoreFinding {
  vulnId: string;
  pkg: string;
  repository: string;
  envId: string;
}

interface IgnoreDialogBase {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  // Called when the dialog has closed and focus is to go back to the control that opened it.
  onClosed?: () => void;
}

export type IgnoreDialogProps = IgnoreDialogBase & { mode: "finding"; finding: IgnoreFinding };

// Validation here is UX only: the server checks every field again (T-34-17). The messages are i18n
// keys, read through t where they are shown.
const ignoreSchema = z.object({
  category: z.string().refine((v) => IGNORE_CATEGORIES.includes(v as IgnoreCategory), {
    message: "vulns.ignore.category.required",
  }),
  reason: z
    .string()
    .trim()
    .min(1, { message: "vulns.ignore.reason.error" })
    .max(REASON_MAX, { message: "vulns.ignore.reason.error" }),
});
type Values = z.input<typeof ignoreSchema>;

type Preset = "d30" | "d90" | "never";

// expiryOf is the instant an expiry preset means, counted from now: null never expires.
function expiryOf(preset: Preset, now: number): string | null {
  switch (preset) {
    case "d30":
      return new Date(now + 30 * DAY_MS).toISOString();
    case "d90":
      return new Date(now + 90 * DAY_MS).toISOString();
    default:
      return null;
  }
}

// OptionRow is one radio choice with its label and, when it has one, a line of explanation.
function OptionRow({
  id,
  value,
  label,
  description,
  disabled,
  describedBy,
}: {
  id: string;
  value: string;
  label: string;
  description?: string;
  disabled?: boolean;
  describedBy?: string;
}) {
  return (
    <div
      className={
        description
          ? "flex min-h-14 items-start gap-3 rounded-lg border p-3"
          : "flex min-h-11 items-center gap-3 rounded-lg border p-3"
      }
    >
      <RadioGroupItem
        value={value}
        id={id}
        disabled={disabled}
        aria-describedby={describedBy}
        className={description ? "mt-0.5" : undefined}
      />
      <Label htmlFor={id} className="flex min-w-0 flex-col items-start gap-0.5">
        <span className="break-words">{label}</span>
        {description ? (
          <span id={describedBy} className="font-normal break-words text-muted-foreground">
            {description}
          </span>
        ) : null}
      </Label>
    </div>
  );
}

function IgnoreFindingForm({
  finding,
  onClose,
  onPendingChange,
}: {
  finding: IgnoreFinding;
  onClose: () => void;
  onPendingChange: (pending: boolean) => void;
}) {
  const t = useT();
  const uid = useId();
  const create = useCreateVulnIgnore();
  const envName = useEnvName(finding.envId);
  const ignoreAll = useNeeds("vulns.ignore_all");
  // A second press can land before the pending state has rendered.
  const submitting = useRef(false);

  const [pkgScope, setPkgScope] = useState<"this" | "any">("this");
  const [imagesScope, setImagesScope] = useState<"this" | "all">(
    finding.repository ? "this" : "all",
  );
  const [envScope, setEnvScope] = useState<"this" | "all">("this");
  const [preset, setPreset] = useState<Preset>("d90");

  const form = useForm<Values>({
    resolver: zodResolver(ignoreSchema),
    defaultValues: { category: "", reason: "" },
    mode: "onChange",
  });
  const category = form.watch("category");
  const reason = form.watch("reason");
  // Validity is read from the schema itself, so the button and the described field cannot disagree.
  const checked = ignoreSchema.safeParse({ category, reason });
  const reasonIssue = checked.success
    ? undefined
    : checked.error.issues.find((i) => i.path[0] === "reason");
  const reasonError =
    form.formState.touchedFields.reason && reasonIssue ? t(reasonIssue.message) : undefined;
  const reasonField = form.register("reason");
  const pending = create.isPending;

  function submit(values: Values) {
    if (submitting.current || create.isPending) return;
    submitting.current = true;
    onPendingChange(true);
    const body: VulnIgnoreCreate = {
      vulnId: finding.vulnId,
      pkg: pkgScope === "this" ? finding.pkg : "",
      repository: imagesScope === "this" ? finding.repository : "",
      category: values.category as IgnoreCategory,
      reason: values.reason.trim(),
      expiresAt: expiryOf(preset, Date.now()),
    };
    create.mutate(
      { envId: envScope === "this" ? finding.envId : null, body },
      {
        onSuccess: () => onClose(),
        onSettled: () => {
          submitting.current = false;
          onPendingChange(false);
        },
      },
    );
  }

  const failure = create.error;
  const wide = imagesScope === "all" || envScope === "all";

  return (
    <form noValidate onSubmit={form.handleSubmit(submit)} className="flex flex-col gap-4">
      {failure ? (
        <Alert variant="destructive" role="alert">
          <AlertDescription>
            {t("vulns.ignore.failed")}
            {failure.detail ? ` ${failure.detail}` : null}
          </AlertDescription>
        </Alert>
      ) : null}
      <fieldset disabled={pending} className="contents">
        <FieldSet>
          <FieldLegend variant="label">{t("vulns.ignore.package.legend")}</FieldLegend>
          <RadioGroup value={pkgScope} onValueChange={(v) => setPkgScope(v as "this" | "any")}>
            <OptionRow
              id={`${uid}-pkg-this`}
              value="this"
              label={t("vulns.ignore.package.this", { name: finding.pkg })}
            />
            <OptionRow id={`${uid}-pkg-any`} value="any" label={t("vulns.ignore.package.any")} />
          </RadioGroup>
        </FieldSet>

        <FieldSet>
          <FieldLegend variant="label">{t("vulns.ignore.images.legend")}</FieldLegend>
          <RadioGroup
            value={imagesScope}
            onValueChange={(v) => setImagesScope(v as "this" | "all")}
          >
            {finding.repository ? (
              <OptionRow
                id={`${uid}-img-this`}
                value="this"
                label={t("vulns.ignore.images.this", { repository: finding.repository })}
              />
            ) : null}
            <OptionRow id={`${uid}-img-all`} value="all" label={t("vulns.ignore.images.all")} />
          </RadioGroup>
        </FieldSet>

        <FieldSet>
          <FieldLegend variant="label">{t("vulns.ignore.environments.legend")}</FieldLegend>
          <RadioGroup value={envScope} onValueChange={(v) => setEnvScope(v as "this" | "all")}>
            <OptionRow
              id={`${uid}-env-this`}
              value="this"
              label={t("vulns.ignore.environments.this", { name: envName })}
            />
            <OptionRow
              id={`${uid}-env-all`}
              value="all"
              label={t("vulns.ignore.environments.all")}
              disabled={!ignoreAll.allowed}
              description={
                ignoreAll.allowed
                  ? undefined
                  : t("vulns.ignore.environments.needs", { needs: ignoreAll.reason ?? "" })
              }
              describedBy={`${uid}-env-all-needs`}
            />
          </RadioGroup>
        </FieldSet>

        <FieldSet>
          <FieldLegend variant="label">{t("vulns.ignore.category.legend")}</FieldLegend>
          <RadioGroup
            value={category}
            onValueChange={(v) =>
              form.setValue("category", v, { shouldValidate: true, shouldTouch: true })
            }
          >
            {IGNORE_CATEGORIES.map((c) => (
              <OptionRow
                key={c}
                id={`${uid}-cat-${c}`}
                value={c}
                label={t(`vulns.ignore.category.${CATEGORY_KEY[c]}.label`)}
                description={t(`vulns.ignore.category.${CATEGORY_KEY[c]}.description`)}
                describedBy={`${uid}-cat-${c}-desc`}
              />
            ))}
          </RadioGroup>
        </FieldSet>

        <Field data-invalid={reasonError ? true : undefined}>
          <FieldLabel htmlFor={`${uid}-reason`}>{t("vulns.ignore.reason.label")}</FieldLabel>
          <Textarea
            id={`${uid}-reason`}
            {...reasonField}
            maxLength={REASON_MAX}
            rows={3}
            autoComplete="off"
            aria-invalid={Boolean(reasonError)}
            aria-describedby={
              reasonError ? `${uid}-reason-help ${uid}-reason-error` : `${uid}-reason-help`
            }
            onChange={(event) => {
              // A reason is one line: a line break or tab typed or pasted becomes a space.
              // biome-ignore lint/suspicious/noControlCharactersInRegex: the server refuses these
              event.target.value = event.target.value.replace(/[\u0000-\u001f\u007f]+/g, " ");
              void reasonField.onChange(event);
            }}
          />
          <div className="flex items-start justify-between gap-2">
            <FieldDescription id={`${uid}-reason-help`}>
              {t("vulns.ignore.reason.help")}
            </FieldDescription>
            <span className="shrink-0 text-xs text-muted-foreground tabular-nums">
              {t("vulns.ignore.reason.counter", { n: reason.length })}
            </span>
          </div>
          {reasonError ? <FieldError id={`${uid}-reason-error`}>{reasonError}</FieldError> : null}
        </Field>

        <FieldSet>
          <FieldLegend variant="label">{t("vulns.ignore.expiry.legend")}</FieldLegend>
          <RadioGroup value={preset} onValueChange={(v) => setPreset(v as Preset)}>
            <OptionRow id={`${uid}-exp-d30`} value="d30" label={t("vulns.ignore.expiry.days30")} />
            <OptionRow id={`${uid}-exp-d90`} value="d90" label={t("vulns.ignore.expiry.days90")} />
            <OptionRow
              id={`${uid}-exp-never`}
              value="never"
              label={t("vulns.ignore.expiry.never")}
            />
          </RadioGroup>
        </FieldSet>

        {wide ? (
          <p className="text-xs text-muted-foreground">
            {t("vulns.ignore.wideScope", {
              id: finding.vulnId,
              images:
                imagesScope === "all"
                  ? t("vulns.ignore.wideImages.all")
                  : t("vulns.ignore.wideImages.repository"),
              envs:
                envScope === "all"
                  ? t("vulns.ignore.wideEnvs.all")
                  : t("vulns.ignore.wideEnvs.this"),
            })}
          </p>
        ) : null}

        <DialogFooter>
          <Button type="button" variant="outline" className={TOUCH_HEIGHT} onClick={onClose}>
            {t("vulns.ignore.cancel")}
          </Button>
          <Button type="submit" className={TOUCH_HEIGHT} disabled={!checked.success || pending}>
            {pending ? (
              <>
                <Spinner aria-hidden="true" />
                {t("vulns.ignore.pending")}
              </>
            ) : (
              t("vulns.ignore.submit")
            )}
          </Button>
        </DialogFooter>
      </fieldset>
    </form>
  );
}

// IgnoreDialog is "Ignore {{id}}" (D-15): the scope, the reason and the expiry of an ignore. Nothing
// is sent until the one accent button is pressed, and it stays disabled until a category is chosen
// and the reason is 1 to 500 characters. It cannot be dismissed while the request is in flight, it
// closes when the server has accepted the ignore, and it stays open with the input kept when the
// server has not.
export function IgnoreDialog(props: IgnoreDialogProps) {
  const t = useT();
  const { open, onOpenChange, onClosed } = props;
  const [pending, setPending] = useState(false);

  return (
    <Dialog
      open={open}
      onOpenChange={(next) => (pending && !next ? undefined : onOpenChange(next))}
    >
      <DialogContent
        className="max-h-[90svh] overflow-y-auto sm:max-w-md"
        aria-describedby={undefined}
        onCloseAutoFocus={(event) => {
          if (onClosed) {
            event.preventDefault();
            onClosed();
          }
        }}
      >
        <DialogHeader>
          <DialogTitle className="break-all">
            {t("vulns.ignore.title", { id: props.finding.vulnId })}
          </DialogTitle>
        </DialogHeader>
        <IgnoreFindingForm
          finding={props.finding}
          onClose={() => onOpenChange(false)}
          onPendingChange={setPending}
        />
      </DialogContent>
    </Dialog>
  );
}
