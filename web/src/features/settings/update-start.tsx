// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQueryClient } from "@tanstack/react-query";
import { type FormEvent, type Ref, type RefObject, useRef, useState } from "react";

import { readReleasesAgain } from "@/api/releases";
import {
  type ReadinessInfo,
  readinessQuery,
  type StartAnswer,
  selfUpdateQuery,
  startSelfUpdate,
  type WatchedUpdate,
  watchUpdate,
} from "@/api/selfupdate";
import { PasswordField } from "@/features/account/password-field";
import { useBlockUnload } from "@/features/backup/restoring-overlay";
import { refusalKey } from "@/features/settings/update-words";
import { useT } from "@/i18n/use-t";

// The password, the request that starts the update and every way in which it is refused (SELF-03,
// SELF-09; D-01 to D-04). The password is in the field and in the one request: the field is not
// controlled, so that it is in no state and in no markup, and the request is made without a
// mutation, so that it is in no cache.

const KEY = "settings.about.update.start";

export interface Refusal {
  // The text of the refusal.
  key: string;
  // Under the password field, or an alert at the top of the stage.
  at: "field" | "alert";
  focus: "field" | "alert" | "close" | "start";
  // What it says of the dialog: an update runs, or there is no way to start one from here.
  closes?: "running" | "closed";
  // The checks of not_ready.
  checks?: ReadinessInfo["checks"];
  // It was TierPlan's answer, after which readiness is read once more.
  answered?: boolean;
  // Readiness is not read after it: Docker did not answer, and a read now would take the field away.
  stays?: boolean;
}

// What the page shows of each answer that refused a start (the UI spec's "Refusals").
export function refusalOf({
  status,
  type,
  fields,
  checks,
}: Extract<StartAnswer, { kind: "refused" }>): Refusal {
  const wrong = fields.some(
    (f) => f.location === "body.currentPassword" && f.message === "current_password_incorrect",
  );
  if (status === 422 && wrong) {
    return { key: refusalKey("current_password_incorrect"), at: "field", focus: "field" };
  }
  const alert: Refusal = { key: refusalKey(type, status), at: "alert", focus: "alert" };
  if (status === 403) return { ...alert, focus: "close", closes: "closed" };
  switch (type) {
    case "rate_limited":
      return { ...alert, focus: "field" };
    case "update_in_progress":
    case "updating":
      return { ...alert, focus: "close", closes: "running" };
    // The last update still goes on on the hosts (D-45). Its sentence comes with a link, so the focus
    // goes to the alert that holds both.
    case "rollout_running":
      return { ...alert, closes: "running" };
    case "shape_unsupported":
      return { ...alert, focus: "close", closes: "closed" };
    case "install_unreadable":
      return { ...alert, focus: "field", stays: true };
    case "busy":
      return { ...alert, focus: "start" };
    case "not_ready":
      return { ...alert, checks };
    default:
      return alert;
  }
}

export function useUpdateStart({
  confirmation,
  shape,
  sending,
  onStarted,
}: {
  // The value that ties the start to the release the person was shown.
  confirmation: string;
  // How TierPlan was installed, from the same readiness answer as confirmation.
  shape: WatchedUpdate["shape"];
  // Set while the request is out. The dialog reads it to stay open.
  sending: RefObject<boolean>;
  // The request is over and there is something to wait for.
  onStarted: () => void;
}) {
  const client = useQueryClient();
  const field = useRef<HTMLInputElement>(null);
  // The confirmation the request that is out was sent with, or null while none is.
  const [sentWith, setSentWith] = useState<string | null>(null);
  const [refusal, setRefusal] = useState<Refusal | null>(null);
  const pending = sentWith !== null;
  useBlockUnload(pending);

  // Everything here happens also when the page was left while the request was out. what is what
  // the page waits for, as it was at the press.
  const answered = (
    what: Pick<WatchedUpdate, "version" | "shape">,
    previous: string | undefined,
    answer: StartAnswer,
  ) => {
    sending.current = false;
    if (field.current) field.current.value = "";
    setSentWith(null);
    if (answer.kind === "refused") {
      setRefusal({ ...refusalOf(answer), answered: true });
    } else {
      watchUpdate(
        answer.kind === "started"
          ? {
              ...what,
              updateId: answer.updateId,
              giveUpAfterSeconds: answer.giveUpAfterSeconds,
            }
          : { ...what, unknown: true, previous },
      );
      onStarted();
    }
    // Nothing reads the state again by itself, so nothing would start to follow what runs.
    void client.invalidateQueries({ queryKey: selfUpdateQuery.queryKey });
  };

  // What a refusal is followed by. The dialog calls it once the refusal is on the page: a read that
  // came back before that would take the refusal away before it was ever shown.
  const reread = (shown: Refusal) => {
    if (!shown.answered || shown.stays) return;
    void client.invalidateQueries({ queryKey: readinessQuery.queryKey });
    if (shown.key === refusalKey("offer_changed")) void readReleasesAgain(client);
  };

  // version is the one on screen, which is what the page waits for.
  const submit = (event: FormEvent, version: string) => {
    event.preventDefault();
    // Set at the press itself, so that a double press sends one request.
    if (sending.current) return;
    const currentPassword = field.current?.value ?? "";
    if (currentPassword === "") {
      setRefusal({ key: refusalKey("password_empty"), at: "field", focus: "field" });
      return;
    }
    sending.current = true;
    setSentWith(confirmation);
    setRefusal(null);
    // What the page knew of before the press. A start that gets no answer goes by it.
    const previous = client.getQueryData(selfUpdateQuery.queryKey)?.last?.updateId;
    void startSelfUpdate({ currentPassword, confirmation }).then((answer) =>
      answered({ version, shape }, previous, answer),
    );
  };

  return {
    field,
    pending,
    sentWith,
    refusal,
    submit,
    reread,
    // What a refusal said no longer holds: a person asked again, or another release is offered. One
    // that closed the way stays.
    forget: () => setRefusal((last) => (last?.closes ? last : null)),
  };
}

// The password field and, while the request is out, what is being waited for. The buttons are in the
// dialog's footer, and belong to this form by its id.
export function UpdateStart({
  id,
  fieldRef,
  pending,
  error,
  onSubmit,
}: {
  id: string;
  fieldRef: Ref<HTMLInputElement>;
  pending: boolean;
  // The text key of what is wrong with the password.
  error?: string;
  onSubmit: (event: FormEvent) => void;
}) {
  const t = useT();
  return (
    <form id={id} noValidate onSubmit={onSubmit} className="flex flex-col gap-2">
      <fieldset disabled={pending} className="min-w-0">
        <PasswordField
          id={`${id}-password`}
          name="currentPassword"
          label={t(`${KEY}.password`)}
          helper={t(`${KEY}.helper`)}
          error={error ? t(error) : undefined}
          autoComplete="current-password"
          showLabel={t(`${KEY}.show`)}
          hideLabel={t(`${KEY}.hide`)}
          inputProps={{ ref: fieldRef }}
        />
      </fieldset>
      {pending ? <p className="text-muted-foreground">{t(`${KEY}.waiting`)}</p> : null}
    </form>
  );
}
