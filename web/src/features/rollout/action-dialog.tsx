// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useMutation, useQueryClient } from "@tanstack/react-query";
import { type FormEvent, type RefObject, useEffect, useId, useRef, useState } from "react";

import {
  endRollout,
  type RolloutAnswer,
  refreshRollout,
  retryRollout,
  skipRollout,
} from "@/api/rollout";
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
import { Spinner } from "@/components/ui/spinner";
import { PasswordField } from "@/features/account/password-field";
import { useBlockUnload } from "@/features/backup/restoring-overlay";
import { useT } from "@/i18n/use-t";

// The confirmation of a decision about a stopped update (FLEET-03; D-15, D-49, D-50; the UI spec's "Confirmation
// dialogs"): what follows, the password and one request. The password is in the field and in that request alone: the
// field is not controlled, so that it is in no state and in no markup, and the request is made with no variables, so
// that the mutation holds none of it.

const KEY = "updateprogress.confirm";
const REFUSAL = "updateprogress.refusal";
const MORE = "updateprogress.stopped.more";

// Buttons are 44px high under 768px.
const TOUCH = "h-11 md:h-8";

// What is to be decided, as it was when the button was pressed: what the person read does not change under them.
export type Action = { runId: string; to: string } & (
  | { action: "retry"; rowId: string; kind: string; environment: string }
  | {
      action: "skip";
      rowId: string;
      kind: string;
      // The heading of the part's block.
      part: string;
      // The version that the part runs and stays on, or "" where that cannot be said.
      staysOn: string;
    }
  | { action: "end" }
);

interface Words {
  title: string;
  paragraphs: string[];
  send: string;
  waiting: string;
}

// The three differ in their texts and in what they send, and in nothing else. more says that other failed parts wait for
// a decision too, so that the update does not go on after this one.
function useWords(action: Action, more: boolean): Words {
  const t = useT();
  const { to } = action;
  switch (action.action) {
    case "retry": {
      const { kind, environment } = action;
      return {
        title: t(`${KEY}.retry.${kind}.title`, { environment }),
        paragraphs: [t(`${KEY}.retry.${kind}.body`, { to }), t(more ? MORE : `${KEY}.retry.after`)],
        send: t("updateprogress.stopped.tryAgain"),
        waiting: t(`${KEY}.starting`),
      };
    }
    case "skip": {
      const { kind, part, staysOn } = action;
      // As of the note of a skipped row (skippedKey): only agents have a button to update them by hand.
      const stays = kind === "agent" ? "staysAgent" : "stays";
      return {
        title: t(`${KEY}.skip.title`),
        paragraphs: [
          staysOn
            ? t(`${KEY}.skip.${stays}`, { part, from: staysOn })
            : t(`${KEY}.skip.left`, { part }),
          t(more ? MORE : `${KEY}.skip.after`),
        ],
        send: t("updateprogress.stopped.skip"),
        waiting: t(`${KEY}.starting`),
      };
    }
    default:
      return {
        title: t(`${KEY}.end.title`, { to }),
        paragraphs: [t(`${KEY}.end.follows`), t(`${KEY}.end.off`), t(`${KEY}.end.final`)],
        send: t("updateprogress.stopped.end"),
        waiting: t(`${KEY}.ending`),
      };
  }
}

function request(action: Action, currentPassword: string): Promise<RolloutAnswer> {
  const { runId } = action;
  if (action.action === "end") return endRollout({ runId, currentPassword });
  const send = action.action === "retry" ? retryRollout : skipRollout;
  return send({ runId, rowId: action.rowId, currentPassword });
}

interface Refusal {
  // The text of the refusal.
  key: string;
  // Under the password field, or an alert above it.
  at: "field" | "alert";
  focus: "field" | "alert" | "close";
  // There is nothing left to decide: the dialog can only be closed.
  movedOn?: boolean;
  // What the page shows may be old, so it is read again.
  reread?: boolean;
}

const EMPTY: Refusal = { key: `${REFUSAL}.password_empty`, at: "field", focus: "field" };

// What the dialog shows of each answer that did not do it. unsure says that an earlier request got no answer: then a
// refusal of this one does not say that nothing was changed.
function refusalOf(answer: Exclude<RolloutAnswer, { kind: "done" }>, unsure: boolean): Refusal {
  const alert = (name: string): Refusal => ({
    key: `${REFUSAL}.${name}`,
    at: "alert",
    focus: "alert",
  });
  // Nothing says whether it happened, so it is never said to have failed.
  if (answer.kind === "noAnswer") return { ...alert("no_answer"), reread: true };
  const unchanged = (name: string) => alert(unsure ? `unsure.${name}` : name);
  const { status, type, fields } = answer;
  const wrong = fields.some(
    (f) => f.location === "body.currentPassword" && f.message === "current_password_incorrect",
  );
  if (status === 422 && wrong) {
    return { key: `${REFUSAL}.password_wrong`, at: "field", focus: "field" };
  }
  if (status === 403) return { ...unchanged("not_allowed"), focus: "close" };
  switch (type) {
    case "rate_limited":
      return { ...alert("rate_limited"), focus: "field" };
    case "rollout_moved_on":
      return { ...unchanged("moved_on"), focus: "close", movedOn: true, reread: true };
    case "updating":
      return unchanged("updating");
    default:
      return unchanged("other");
  }
}

interface FlowProps {
  action: Action;
  // Other failed parts wait for a decision too.
  more: boolean;
  // The run of which a request got no answer, until a later one is done. It is the caller's, so that it outlives the
  // dialog.
  unanswered: RefObject<string | null>;
  onClose: () => void;
  // It was done.
  onDone: () => void;
  // Set as soon as the request is sent, before anything is drawn.
  onSend: () => void;
  // Set while the request is out. The dialog reads it to stay open.
  sending: RefObject<boolean>;
}

// Everything inside the dialog. It is mounted when the dialog opens and dropped when it closes.
function Flow({ action, more, unanswered, onClose, onDone, onSend, sending }: FlowProps) {
  const t = useT();
  const client = useQueryClient();
  const words = useWords(action, more);
  const form = useId();
  const field = useRef<HTMLInputElement>(null);
  const [refusal, setRefusal] = useState<Refusal | null>(null);

  const forget = () => {
    if (field.current) field.current.value = "";
  };
  const send = useMutation({
    mutationFn: () => request(action, field.current?.value ?? ""),
    gcTime: 0,
    // It is sent also where the browser takes itself to be offline, and then there is no answer.
    networkMode: "always",
    onSuccess: (answer) => {
      sending.current = false;
      forget();
      if (answer.kind === "done") {
        unanswered.current = null;
        onDone();
        return;
      }
      const told = refusalOf(answer, unanswered.current === action.runId);
      if (answer.kind === "noAnswer") unanswered.current = action.runId;
      setRefusal(told);
      if (told.reread) refreshRollout(client);
    },
  });
  const pending = send.isPending;
  useBlockUnload(pending);
  const { reset } = send;
  useEffect(() => reset, [reset]);

  const close = useRef<HTMLButtonElement>(null);
  const alert = useRef<HTMLDivElement>(null);
  // Once the refusal is on the page, the focus goes where it sends it: the field can take it only when it is no longer
  // disabled. It runs once for each refusal.
  const told = useRef<Refusal>(null);
  useEffect(() => {
    if (!refusal || pending || told.current === refusal) return;
    told.current = refusal;
    ({ field, alert, close })[refusal.focus].current?.focus();
  }, [refusal, pending]);

  const movedOn = refusal?.movedOn ?? false;
  const submit = (event: FormEvent) => {
    event.preventDefault();
    // Set at the press itself, so that a double press sends one request.
    if (sending.current || movedOn) return;
    if (!field.current?.value) {
      // Each press is a refusal of its own, so that the focus goes to the field each time.
      setRefusal({ ...EMPTY });
      return;
    }
    sending.current = true;
    setRefusal(null);
    onSend();
    send.mutate();
  };

  return (
    <>
      {/* A long title scrolls by itself: it must not push the buttons out of a low window. */}
      <DialogHeader className="max-h-[30svh] shrink-0 overflow-y-auto">
        <DialogTitle className="text-base leading-6 font-semibold wrap-anywhere">
          {words.title}
        </DialogTitle>
      </DialogHeader>
      <div
        data-slot="action-body"
        className="-mx-4 flex min-h-0 flex-col gap-4 overflow-y-auto px-4 wrap-anywhere"
      >
        <DialogDescription asChild className="flex flex-col gap-2 text-foreground">
          <div>
            {words.paragraphs.map((paragraph) => (
              <p key={paragraph}>{paragraph}</p>
            ))}
          </div>
        </DialogDescription>
        {refusal?.at === "alert" ? (
          <Alert ref={alert} tabIndex={-1} variant="destructive">
            <AlertDescription>{t(refusal.key)}</AlertDescription>
          </Alert>
        ) : null}
        <form id={form} noValidate onSubmit={submit}>
          <fieldset disabled={pending || movedOn} className="min-w-0">
            <PasswordField
              id={`${form}-password`}
              name="currentPassword"
              label={t(`${KEY}.password`)}
              helper={t(`${KEY}.helper`)}
              error={refusal?.at === "field" ? t(refusal.key) : undefined}
              autoComplete="current-password"
              showLabel={t(`${KEY}.show`)}
              hideLabel={t(`${KEY}.hide`)}
              inputProps={{ ref: field }}
            />
          </fieldset>
        </form>
      </div>
      <DialogFooter className="shrink-0">
        <Button
          ref={close}
          type="button"
          variant="outline"
          className={TOUCH}
          // Nothing can be taken back while the request is out.
          disabled={pending}
          onClick={() => {
            if (!sending.current) onClose();
          }}
        >
          {t(movedOn ? `${KEY}.close` : `${KEY}.keep`)}
        </Button>
        {movedOn ? null : (
          <Button type="submit" form={form} className={TOUCH} aria-disabled={pending || undefined}>
            {pending ? (
              <Spinner role="presentation" aria-label={undefined} aria-hidden="true" />
            ) : null}
            {pending ? words.waiting : words.send}
          </Button>
        )}
      </DialogFooter>
    </>
  );
}

export function ActionDialog({
  open,
  returnFocus,
  onClose,
  ...flow
}: Omit<FlowProps, "sending"> & {
  open: boolean;
  // Puts the focus where it belongs once the dialog is gone.
  returnFocus: () => void;
}) {
  const content = useRef<HTMLDivElement>(null);
  const sending = useRef(false);
  return (
    <Dialog
      open={open}
      // Escape and a click outside close it, except while the request is out.
      onOpenChange={(next) => {
        if (!next && !sending.current) onClose();
      }}
    >
      <DialogContent
        ref={content}
        showCloseButton={false}
        className="flex max-h-[calc(100svh-2rem)] flex-col sm:max-w-lg"
        // The focus goes to the dialog itself, so that its title is read; Tab reaches the first control.
        onOpenAutoFocus={(event) => {
          event.preventDefault();
          content.current?.focus();
        }}
        onCloseAutoFocus={(event) => {
          event.preventDefault();
          returnFocus();
        }}
      >
        <Flow {...flow} onClose={onClose} sending={sending} />
      </DialogContent>
    </Dialog>
  );
}
