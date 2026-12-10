// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { type FormEvent, useId, useRef, useState } from "react";

import { Alert, AlertDescription } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Field, FieldDescription, FieldError, FieldLabel } from "@/components/ui/field";
import { Spinner } from "@/components/ui/spinner";
import { Textarea } from "@/components/ui/textarea";
import { reasonClause } from "@/features/vulns/scan-step-rows";
import { thresholdText } from "@/features/vulns/vuln-badge";
import { useT } from "@/i18n/use-t";

// The reason dialog of an override (GATE-04, UI-SPEC S4, D-14 to D-16). It lists the images a reason will
// cover, takes the reason, and hands both to the caller, which starts the deploy or update with them. It
// sends exactly the keys it lists and never one it did not show. The server checks the reason and the keys
// again; what is checked here is only for the person's sake.

// The longest a reason may be, the server's own limit (1 to 500 characters after trimming).
const REASON_MAX = 500;

export interface OverrideKey {
  // The key the override names, in the form the server reads it.
  key: string;
  // The image reference as the review or the refusal shows it.
  image: string;
  platform?: string;
  // The words for the findings that block it ("2 Critical · 1 High"), for a blocked image.
  breakdown?: string;
  // The server's failure code, for an image that could not be checked. Worded here: the scanner's own text is
  // never drawn.
  reason?: string;
}

// What the override is for: a stack deploy or update, or a service create or edit.
export type OverrideKind = "deploy" | "update" | "create" | "edit";

export interface VulnOverrideDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  kind: OverrideKind;
  envName: string;
  // The block threshold as a score.
  threshold?: number;
  keys: readonly OverrideKey[];
  // Starts the deploy or update with the override. A rejection keeps the dialog open with the reason typed.
  onConfirm: (reason: string, keys: string[]) => Promise<void>;
}

// oneLine is a reason as one line of at most the limit: a line break or tab typed or pasted becomes a space,
// and a paste stops at the limit.
function oneLine(text: string): string {
  // biome-ignore lint/suspicious/noControlCharactersInRegex: the server refuses these
  return text.replace(/[\u0000-\u001f\u007f]+/g, " ").slice(0, REASON_MAX);
}

// errorCode reads the problem type of a failed start, whatever class the caller's request threw.
function errorCode(err: unknown): string | undefined {
  if (typeof err !== "object" || err === null) return undefined;
  const { type, code } = err as { type?: unknown; code?: unknown };
  if (typeof type === "string") return type;
  return typeof code === "string" ? code : undefined;
}

// failureKey is the words of a start the server refused. A refusal this build has no words for reads as
// the generic sentence: the server's own text is never drawn.
function failureKey(kind: OverrideKind, err: unknown): string {
  switch (errorCode(err)) {
    case "vuln_override_not_allowed":
      return "vulnsGate.override.failed.notAllowed";
    case "vuln_override_forbidden":
      return "vulnsGate.override.failed.forbidden";
    // A service's create or edit has its own words: the person is told to go back to the review.
    case "vuln_override_keys":
      return kind === "create" || kind === "edit"
        ? "vulnsGate.override.failed.changeMoved"
        : "vulnsGate.override.failed.moved";
    case "draft_changed":
    case "target_changed":
      return "vulnsGate.override.failed.moved";
    // The update route's own refusals: the registry's digest is not the one the update was confirmed for, the
    // workload is already current, or this version failed before. Retrying the same request cannot change any
    // of them, so none reads as "Try again".
    case "update_moved":
      return "vulnsGate.override.failed.updateMoved";
    case "nothing_to_update":
      return "vulnsGate.override.failed.nothingToUpdate";
    case "previously_failed":
      return "vulnsGate.override.failed.previouslyFailed";
    case "vuln_override_reason":
      return "vulnsGate.override.failed.reasonRefused";
    // The service routes' own refusals: the service moved on since the review, or the name was taken.
    case "service_changed":
      return "vulnsGate.override.failed.serviceChanged";
    case "service_name_taken":
      return "vulnsGate.override.failed.nameTaken";
    case "operation_locked":
      return "stackConverge.lock.refused";
    default:
      return `vulnsGate.override.failed.${kind}`;
  }
}

function CoveredRow({ item }: { item: OverrideKey }) {
  const t = useT();
  return (
    <li className="flex flex-col gap-1">
      <span className="flex flex-wrap items-start gap-x-2 gap-y-1">
        <span className="min-w-0 font-mono text-sm break-all">{item.image}</span>
        {item.platform ? (
          <Badge variant="outline" className="font-mono">
            {item.platform}
          </Badge>
        ) : null}
      </span>
      {item.breakdown ? (
        <span className="text-xs text-muted-foreground break-words">{item.breakdown}</span>
      ) : item.reason ? (
        <span className="text-xs text-muted-foreground break-words">
          {t("vulnsGate.override.couldntCheck", {
            reason: reasonClause(t, item.reason, item.platform ?? ""),
          })}
        </span>
      ) : null}
    </li>
  );
}

function OverrideForm({
  props,
  unverifiedOnly,
  onClose,
  onPendingChange,
}: {
  props: VulnOverrideDialogProps;
  // Every key is an image that could not be checked, so there is no threshold to name.
  unverifiedOnly: boolean;
  onClose: () => void;
  onPendingChange: (pending: boolean) => void;
}) {
  const t = useT();
  const uid = useId();
  const { kind, envName, threshold, keys, onConfirm } = props;
  const [reason, setReason] = useState("");
  const [touched, setTouched] = useState(false);
  const [pending, setPending] = useState(false);
  const [failure, setFailure] = useState<string | undefined>(undefined);
  // A second press can land before the pending state has rendered.
  const submitting = useRef(false);

  const trimmed = reason.trim();
  const valid = trimmed.length >= 1 && trimmed.length <= REASON_MAX;
  const error = touched && !valid ? t("vulnsGate.override.reason.error") : undefined;
  const helpId = `${uid}-reason-help`;
  const errorId = `${uid}-reason-error`;

  function submit(event: FormEvent) {
    event.preventDefault();
    if (submitting.current || pending) return;
    setTouched(true);
    if (!valid) return;
    submitting.current = true;
    setPending(true);
    setFailure(undefined);
    onPendingChange(true);
    onConfirm(
      trimmed,
      keys.map((k) => k.key),
    )
      .then(() => onClose())
      .catch((err: unknown) => setFailure(failureKey(kind, err)))
      .finally(() => {
        submitting.current = false;
        setPending(false);
        onPendingChange(false);
      });
  }

  return (
    <form noValidate onSubmit={submit} className="flex min-h-0 flex-col gap-4">
      <p className="text-sm break-words text-muted-foreground">
        {t(`vulnsGate.override.description${unverifiedOnly ? "Unverified" : ""}.${kind}`, {
          count: keys.length,
          environment: envName,
          threshold: thresholdText(t, threshold),
        })}
      </p>
      <ul
        aria-label={t("vulnsGate.override.coveredLabel")}
        className="flex max-h-[30svh] flex-col gap-2 overflow-y-auto"
      >
        {keys.map((item) => (
          <CoveredRow key={item.key} item={item} />
        ))}
      </ul>
      <Field data-invalid={error ? true : undefined}>
        <FieldLabel htmlFor={`${uid}-reason`}>{t("vulnsGate.override.reason.label")}</FieldLabel>
        <Textarea
          id={`${uid}-reason`}
          // The reason is the point of the dialog, so it takes focus on open.
          autoFocus
          value={reason}
          maxLength={REASON_MAX}
          rows={3}
          autoComplete="off"
          className="h-24 break-words"
          aria-invalid={Boolean(error)}
          aria-describedby={error ? `${helpId} ${errorId}` : helpId}
          readOnly={pending}
          onBlur={() => setTouched(true)}
          onChange={(event) => {
            setTouched(true);
            setReason(oneLine(event.target.value));
          }}
        />
        <div className="flex items-start justify-between gap-2">
          <FieldDescription id={helpId}>{t("vulnsGate.override.reason.help")}</FieldDescription>
          <span className="shrink-0 text-xs text-muted-foreground tabular-nums">
            {t("vulnsGate.override.reason.counter", { n: reason.length })}
          </span>
        </div>
        {error ? <FieldError id={errorId}>{error}</FieldError> : null}
      </Field>
      {failure ? (
        <Alert variant="destructive" role="alert">
          <AlertDescription>{t(failure, { environment: envName, env: envName })}</AlertDescription>
        </Alert>
      ) : null}
      <DialogFooter>
        <Button
          type="button"
          variant="outline"
          className="max-md:h-11"
          aria-disabled={pending || undefined}
          onClick={() => {
            if (!pending) onClose();
          }}
        >
          {t("vulnsGate.override.dismiss")}
        </Button>
        {/* aria-disabled and not disabled, so a held-back Confirm stays in the tab order and says why. */}
        <Button
          type="submit"
          variant="destructive"
          className="max-md:h-11"
          aria-disabled={!valid || pending || undefined}
        >
          {pending ? (
            <>
              <Spinner aria-hidden="true" />
              {t("vulnsGate.override.confirm.pending")}
            </>
          ) : (
            t(`vulnsGate.override.confirm.${kind}`)
          )}
        </Button>
      </DialogFooter>
    </form>
  );
}

// VulnOverrideDialog is "Deploy with known vulnerabilities?": the images a reason covers, the reason, and
// the one destructive button. It cannot be dismissed while the start is in flight, and a start the server
// refuses stays in the dialog with the reason kept.
export function VulnOverrideDialog(props: VulnOverrideDialogProps) {
  const t = useT();
  const { open, onOpenChange, kind, keys } = props;
  const [pending, setPending] = useState(false);
  // Only keys that could not be checked: the title says the scan was never finished.
  const unverifiedOnly = keys.length > 0 && keys.every((k) => !k.breakdown && k.reason);
  return (
    <Dialog
      open={open}
      onOpenChange={(next) => (pending && !next ? undefined : onOpenChange(next))}
    >
      <DialogContent
        className="flex max-h-[90svh] flex-col overflow-hidden sm:max-w-md"
        aria-describedby={undefined}
        // The overlay is not a way out while the start runs.
        onInteractOutside={(event) => {
          if (pending) event.preventDefault();
        }}
      >
        <DialogHeader>
          <DialogTitle className="break-words">
            {t(`vulnsGate.override.title.${kind}.${unverifiedOnly ? "unverified" : "blocked"}`)}
          </DialogTitle>
        </DialogHeader>
        <OverrideForm
          props={props}
          unverifiedOnly={unverifiedOnly}
          onClose={() => onOpenChange(false)}
          onPendingChange={setPending}
        />
      </DialogContent>
    </Dialog>
  );
}
