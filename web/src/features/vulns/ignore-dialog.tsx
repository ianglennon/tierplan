// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { zodResolver } from "@hookform/resolvers/zod";
import { CalendarDays } from "lucide-react";
import { type ReactNode, useId, useRef, useState } from "react";
import { useForm } from "react-hook-form";

import {
  IGNORE_CATEGORIES,
  type IgnoreCategory,
  useCreateVulnIgnore,
  useUpdateVulnIgnore,
  type VulnIgnore,
  type VulnIgnoreCreate,
} from "@/api/vuln-ignores";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { Calendar } from "@/components/ui/calendar";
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
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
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

// categoryLabelKey is the i18n key of a category's name ("Not affected"), for the lists.
export function categoryLabelKey(category: IgnoreCategory): string {
  return `vulns.ignore.category.${CATEGORY_KEY[category]}.label`;
}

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

export type IgnoreDialogProps = IgnoreDialogBase &
  // Ignore a finding: everything but the reason, category and expiry comes from the row.
  (
    | { mode: "finding"; finding: IgnoreFinding }
    // Add an ignore from a settings list. With an envId it is the environment's list, whose ignore
    // may still be made for every environment; without one it is the list of every environment.
    | { mode: "add"; envId?: string }
    // Change an ignore's category, reason and expiry. Its scope is shown and never changes.
    | { mode: "edit"; ignore: VulnIgnore }
  );

// Validation here is UX only: the server checks every field again (T-34-17). The messages are i18n
// keys, read through t where they are shown.
function schemaFor(requireId: boolean) {
  return z.object({
    vulnId: requireId
      ? z
          .string()
          .trim()
          .min(1, { message: "vulns.ignore.vulnId.error" })
          .max(128, { message: "vulns.ignore.vulnId.error" })
      : z.string(),
    pkg: z.string().max(256),
    repository: z.string().max(512),
    category: z.string().refine((v) => IGNORE_CATEGORIES.includes(v as IgnoreCategory), {
      message: "vulns.ignore.category.required",
    }),
    reason: z
      .string()
      .trim()
      .min(1, { message: "vulns.ignore.reason.error" })
      .max(REASON_MAX, { message: "vulns.ignore.reason.error" }),
  });
}
const addSchema = schemaFor(true);
const plainSchema = schemaFor(false);
type Values = z.input<typeof plainSchema>;

type Preset = "d30" | "d90" | "never" | "custom";

function startOfDay(date: Date): number {
  return new Date(date.getFullYear(), date.getMonth(), date.getDate()).getTime();
}

function endOfDay(date: Date): Date {
  return new Date(date.getFullYear(), date.getMonth(), date.getDate(), 23, 59, 59, 999);
}

interface Expiry {
  // The instant to send, null for never. Undefined while the choice is not a valid expiry.
  expiresAt: string | null | undefined;
  // Set when the chosen date is not after today.
  pastError: boolean;
}

// resolveExpiry is the instant an expiry choice means, counted from now. A preset counts days from
// now; a picked date runs to the end of that day in the browser's time zone and must be after today;
// an edit that left the ignore's own date alone sends that date as it was.
function resolveExpiry(
  preset: Preset,
  picked: Date | undefined,
  original: string | null | undefined,
  now: number,
): Expiry {
  switch (preset) {
    case "d30":
      return { expiresAt: new Date(now + 30 * DAY_MS).toISOString(), pastError: false };
    case "d90":
      return { expiresAt: new Date(now + 90 * DAY_MS).toISOString(), pastError: false };
    case "never":
      return { expiresAt: null, pastError: false };
    default:
      if (picked) {
        const past = startOfDay(picked) <= startOfDay(new Date(now));
        return { expiresAt: past ? undefined : endOfDay(picked).toISOString(), pastError: past };
      }
      if (original) {
        const past = new Date(original).getTime() <= now;
        return { expiresAt: past ? undefined : original, pastError: past };
      }
      return { expiresAt: undefined, pastError: false };
  }
}

const dateFormat = () => new Intl.DateTimeFormat(undefined, { dateStyle: "medium" });

// OptionRow is one radio choice with its label and, when it has one, a line of explanation. A
// trailing element sits at the end of the row, outside the label.
function OptionRow({
  id,
  value,
  label,
  description,
  disabled,
  describedBy,
  trailing,
}: {
  id: string;
  value: string;
  label: string;
  description?: string;
  disabled?: boolean;
  describedBy?: string;
  trailing?: ReactNode;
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
        aria-describedby={description ? describedBy : undefined}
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
      {trailing ? <div className="ml-auto shrink-0 text-muted-foreground">{trailing}</div> : null}
    </div>
  );
}

// ExpiryField is "Ignore for": 30 days, 90 days, never, or until a picked date. A preset shows the
// date it comes to.
function ExpiryField({
  uid,
  preset,
  onPreset,
  picked,
  onPick,
  pastError,
  now,
}: {
  uid: string;
  preset: Preset;
  onPreset: (preset: Preset) => void;
  picked: Date | undefined;
  onPick: (date: Date | undefined) => void;
  pastError: boolean;
  now: number;
}) {
  const t = useT();
  const [calendarOpen, setCalendarOpen] = useState(false);
  const day = dateFormat();
  const errorId = `${uid}-exp-error`;
  return (
    <FieldSet>
      <FieldLegend variant="label">{t("vulns.ignore.expiry.legend")}</FieldLegend>
      <RadioGroup
        value={preset}
        onValueChange={(v) => onPreset(v as Preset)}
        aria-describedby={pastError ? errorId : undefined}
      >
        <OptionRow
          id={`${uid}-exp-d30`}
          value="d30"
          label={t("vulns.ignore.expiry.days30")}
          trailing={<span className="text-xs">{day.format(new Date(now + 30 * DAY_MS))}</span>}
        />
        <OptionRow
          id={`${uid}-exp-d90`}
          value="d90"
          label={t("vulns.ignore.expiry.days90")}
          trailing={<span className="text-xs">{day.format(new Date(now + 90 * DAY_MS))}</span>}
        />
        <OptionRow id={`${uid}-exp-never`} value="never" label={t("vulns.ignore.expiry.never")} />
        <OptionRow
          id={`${uid}-exp-custom`}
          value="custom"
          label={t("vulns.ignore.expiry.custom")}
          trailing={
            <Popover
              open={calendarOpen}
              onOpenChange={(next) => {
                setCalendarOpen(next);
                if (next) onPreset("custom");
              }}
            >
              <PopoverTrigger asChild>
                <Button type="button" variant="outline" size="sm" className="max-md:h-11">
                  <CalendarDays aria-hidden="true" />
                  {picked ? day.format(picked) : t("vulns.ignore.expiry.pickDate")}
                </Button>
              </PopoverTrigger>
              <PopoverContent align="end" className="w-auto p-0">
                <Calendar
                  mode="single"
                  selected={picked}
                  defaultMonth={picked}
                  onSelect={(date) => {
                    onPick(date);
                    onPreset("custom");
                    if (date) setCalendarOpen(false);
                  }}
                />
              </PopoverContent>
            </Popover>
          }
        />
      </RadioGroup>
      {pastError ? (
        <FieldError id={errorId}>{t("vulns.ignore.expiry.pastError")}</FieldError>
      ) : null}
    </FieldSet>
  );
}

// ReadOnlyScope is the scope of an ignore being edited: shown, never changed.
function ReadOnlyScope({ ignore }: { ignore: VulnIgnore }) {
  const t = useT();
  const envName = useEnvName(ignore.envId ?? "");
  return (
    <div className="flex flex-col gap-1 rounded-lg border bg-muted/40 p-3 text-sm">
      <p className="break-all">
        <span className="text-muted-foreground">{t("vulns.ignore.package.legend")}: </span>
        {ignore.pkg || t("vulns.ignore.anyPackage")}
      </p>
      <p className="break-all">
        <span className="text-muted-foreground">{t("vulns.ignore.columns.scope")}: </span>
        {t("vulns.ignore.scope", {
          images: ignore.repository || t("vulns.ignore.allImages"),
          environments: ignore.envId ? envName : t("vulns.ignore.allEnvironments"),
        })}
      </p>
      <p className="text-xs text-muted-foreground">{t("vulns.ignore.scopeFixed")}</p>
    </div>
  );
}

type Scope = "this" | "any";

function IgnoreForm({
  props,
  onClose,
  onPendingChange,
}: {
  props: IgnoreDialogProps;
  onClose: () => void;
  onPendingChange: (pending: boolean) => void;
}) {
  const t = useT();
  const uid = useId();
  const create = useCreateVulnIgnore();
  const update = useUpdateVulnIgnore();
  const ignoreAll = useNeeds("vulns.ignore_all");
  // A second press can land before the pending state has rendered.
  const submitting = useRef(false);

  const finding = props.mode === "finding" ? props.finding : undefined;
  const editing = props.mode === "edit" ? props.ignore : undefined;
  // The environment the ignore is made in: the finding's, the list's, or none for the list of every
  // environment.
  const envId = finding ? finding.envId : props.mode === "add" ? props.envId : undefined;
  const envName = useEnvName(envId ?? "");

  const [pkgScope, setPkgScope] = useState<Scope>("this");
  const [imagesScope, setImagesScope] = useState<"this" | "all">(
    finding?.repository ? "this" : "all",
  );
  const [envScope, setEnvScope] = useState<"this" | "all">("this");
  const originalExpiry = editing ? editing.expiresAt : undefined;
  const [preset, setPreset] = useState<Preset>(
    editing ? (editing.expiresAt ? "custom" : "never") : "d90",
  );
  const [picked, setPicked] = useState<Date | undefined>(undefined);

  const form = useForm<Values>({
    resolver: zodResolver(props.mode === "add" ? addSchema : plainSchema),
    defaultValues: {
      vulnId: "",
      pkg: "",
      repository: "",
      category: editing?.category ?? "",
      reason: editing?.reason ?? "",
    },
    mode: "onChange",
  });
  const values = form.watch();
  const { category, reason } = values;
  const touched = form.formState.touchedFields;

  // Validity is read from the schema itself, so the button and the described fields cannot disagree.
  const checked = (props.mode === "add" ? addSchema : plainSchema).safeParse(values);
  const issueOf = (field: string) =>
    checked.success ? undefined : checked.error.issues.find((i) => i.path[0] === field);
  const reasonIssue = issueOf("reason");
  const reasonError = touched.reason && reasonIssue ? t(reasonIssue.message) : undefined;
  const idIssue = issueOf("vulnId");
  const idError = touched.vulnId && idIssue ? t(idIssue.message) : undefined;
  // A category is never an error until the person has moved on to the reason.
  const categoryError =
    !category && touched.reason ? t("vulns.ignore.category.required") : undefined;

  const now = Date.now();
  const expiry = resolveExpiry(preset, picked, originalExpiry, now);

  const reasonField = form.register("reason");
  const idField = form.register("vulnId");
  const pkgField = form.register("pkg");
  const repositoryField = form.register("repository");

  const active = editing ? update : create;
  const pending = active.isPending;
  const failure = active.error;

  function submit(v: Values) {
    if (submitting.current || pending || expiry.expiresAt === undefined) return;
    submitting.current = true;
    onPendingChange(true);
    const settle = {
      onSuccess: () => onClose(),
      onSettled: () => {
        submitting.current = false;
        onPendingChange(false);
      },
    };
    const common = {
      category: v.category as IgnoreCategory,
      reason: v.reason.trim(),
      expiresAt: expiry.expiresAt,
    };
    if (editing) {
      update.mutate({ ignore: editing, body: common }, settle);
      return;
    }
    const body: VulnIgnoreCreate = finding
      ? {
          vulnId: finding.vulnId,
          pkg: pkgScope === "this" ? finding.pkg : "",
          repository: imagesScope === "this" ? finding.repository : "",
          ...common,
        }
      : { vulnId: v.vulnId.trim(), pkg: v.pkg.trim(), repository: v.repository.trim(), ...common };
    create.mutate({ envId: envId && envScope === "this" ? envId : null, body }, settle);
  }

  // The wide-scope note: a finding's ignore for every image or every environment, or an ignore that
  // names no image.
  const noteId = finding ? finding.vulnId : values.vulnId.trim();
  const allImages = finding ? imagesScope === "all" : values.repository.trim() === "";
  const allEnvs = !envId || envScope === "all";
  const note = !editing && noteId !== "" && (allImages || allEnvs);

  const mustPickDate = preset === "custom" && expiry.expiresAt === undefined && !expiry.pastError;
  const canSubmit = checked.success && expiry.expiresAt !== undefined && !mustPickDate && !pending;

  const primary = editing
    ? t("vulns.ignore.save")
    : props.mode === "add"
      ? t("vulns.ignore.add")
      : t("vulns.ignore.submit");
  const dismiss = editing
    ? t("vulns.ignore.discardChanges")
    : props.mode === "add"
      ? t("vulns.ignore.discard")
      : t("vulns.ignore.cancel");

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
        {props.mode === "add" ? (
          <>
            <Field data-invalid={idError ? true : undefined}>
              <FieldLabel htmlFor={`${uid}-id`}>{t("vulns.ignore.vulnId.label")}</FieldLabel>
              <Input
                id={`${uid}-id`}
                {...idField}
                maxLength={128}
                autoComplete="off"
                spellCheck={false}
                placeholder={t("vulns.ignore.vulnId.placeholder")}
                className={`${TOUCH_HEIGHT} font-mono`}
                aria-invalid={Boolean(idError)}
                aria-describedby={idError ? `${uid}-id-help ${uid}-id-error` : `${uid}-id-help`}
              />
              <FieldDescription id={`${uid}-id-help`}>
                {t("vulns.ignore.vulnId.help")}
              </FieldDescription>
              {idError ? <FieldError id={`${uid}-id-error`}>{idError}</FieldError> : null}
            </Field>
            <Field>
              <FieldLabel htmlFor={`${uid}-pkg`}>{t("vulns.ignore.package.optional")}</FieldLabel>
              <Input
                id={`${uid}-pkg`}
                {...pkgField}
                maxLength={256}
                autoComplete="off"
                spellCheck={false}
                className={`${TOUCH_HEIGHT} font-mono`}
              />
            </Field>
            <Field>
              <FieldLabel htmlFor={`${uid}-repo`}>
                {t("vulns.ignore.repository.optional")}
              </FieldLabel>
              <Input
                id={`${uid}-repo`}
                {...repositoryField}
                maxLength={512}
                autoComplete="off"
                spellCheck={false}
                placeholder="docker.io/library/nginx"
                className={`${TOUCH_HEIGHT} font-mono`}
                aria-describedby={`${uid}-repo-help`}
              />
              <FieldDescription id={`${uid}-repo-help`}>
                {t("vulns.ignore.repository.help")}
              </FieldDescription>
            </Field>
          </>
        ) : null}

        {finding ? (
          <>
            <FieldSet>
              <FieldLegend variant="label">{t("vulns.ignore.package.legend")}</FieldLegend>
              <RadioGroup value={pkgScope} onValueChange={(v) => setPkgScope(v as Scope)}>
                <OptionRow
                  id={`${uid}-pkg-this`}
                  value="this"
                  label={t("vulns.ignore.package.this", { name: finding.pkg })}
                />
                <OptionRow
                  id={`${uid}-pkg-any`}
                  value="any"
                  label={t("vulns.ignore.package.any")}
                />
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
          </>
        ) : null}

        {editing ? <ReadOnlyScope ignore={editing} /> : null}

        {envId ? (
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
        ) : null}

        <FieldSet>
          <FieldLegend variant="label">{t("vulns.ignore.category.legend")}</FieldLegend>
          <RadioGroup
            value={category}
            aria-describedby={categoryError ? `${uid}-cat-error` : undefined}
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
          {categoryError ? <FieldError id={`${uid}-cat-error`}>{categoryError}</FieldError> : null}
        </FieldSet>

        <Field data-invalid={reasonError ? true : undefined}>
          <FieldLabel htmlFor={`${uid}-reason`}>{t("vulns.ignore.reason.label")}</FieldLabel>
          <Textarea
            id={`${uid}-reason`}
            {...reasonField}
            maxLength={REASON_MAX}
            rows={3}
            autoComplete="off"
            className="break-words"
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

        <ExpiryField
          uid={uid}
          preset={preset}
          onPreset={setPreset}
          picked={picked}
          onPick={setPicked}
          pastError={expiry.pastError}
          now={now}
        />

        {note ? (
          <p className="text-xs text-muted-foreground">
            {t("vulns.ignore.wideScope", {
              id: noteId,
              images: allImages
                ? t("vulns.ignore.wideImages.all")
                : t("vulns.ignore.wideImages.repository"),
              envs: allEnvs ? t("vulns.ignore.wideEnvs.all") : t("vulns.ignore.wideEnvs.this"),
            })}
          </p>
        ) : null}

        <DialogFooter>
          <Button type="button" variant="outline" className={TOUCH_HEIGHT} onClick={onClose}>
            {dismiss}
          </Button>
          <Button type="submit" className={TOUCH_HEIGHT} disabled={!canSubmit}>
            {pending ? (
              <>
                <Spinner aria-hidden="true" />
                {t("vulns.ignore.pending")}
              </>
            ) : (
              primary
            )}
          </Button>
        </DialogFooter>
      </fieldset>
    </form>
  );
}

// IgnoreDialog is "Ignore {{id}}" (D-15): the scope, the reason and the expiry of an ignore, from a
// finding's row or added or edited from a settings list. Nothing is sent until the one accent button
// is pressed, and it stays disabled until a category is chosen, the reason is 1 to 500 characters and
// the expiry is a date after today. It cannot be dismissed while the request is in flight, it closes
// when the server has accepted the ignore, and it stays open with the input kept when the server has
// not.
export function IgnoreDialog(props: IgnoreDialogProps) {
  const t = useT();
  const { open, onOpenChange, onClosed } = props;
  const [pending, setPending] = useState(false);

  const title =
    props.mode === "finding"
      ? t("vulns.ignore.title", { id: props.finding.vulnId })
      : props.mode === "edit"
        ? t("vulns.ignore.titleEdit", { id: props.ignore.vulnId })
        : t("vulns.ignore.titleAdd");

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
          <DialogTitle className="break-all">{title}</DialogTitle>
        </DialogHeader>
        <IgnoreForm
          props={props}
          onClose={() => onOpenChange(false)}
          onPendingChange={setPending}
        />
      </DialogContent>
    </Dialog>
  );
}
