// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { createElement } from "react";
import { toast } from "sonner";

import i18n from "@/i18n";

// UI-SPEC "Toasts": success lasts 4 seconds and is announced politely, an error
// lasts 8 seconds and is announced assertively. The sonner region itself is
// polite, so the message carries its own live-region role.
export const SUCCESS_TOAST_MS = 4000;
export const ERROR_TOAST_MS = 8000;

// A toast's text is cut at three lines (UI-SPEC "Truncation"); a message longer
// than that is a sign it belongs in a dialog.
const CLAMP = "line-clamp-3 break-words";

export function toastSuccess(message: string): void {
  toast.success(createElement("span", { role: "status", className: CLAMP }, message), {
    duration: SUCCESS_TOAST_MS,
  });
}

// toastUpdating says why a change was refused while TierPlan is updated. It has one id, so that
// repeats replace it: any number of refusals leave one toast (D-44).
export function toastUpdating(
  message: string = i18n.t("common.updating.toast", { ns: "common" }),
): void {
  toast.error(createElement("span", { role: "alert", className: CLAMP }, message), {
    id: "updating",
    duration: ERROR_TOAST_MS,
  });
}

// toastError reports a failure. A general failure, which useT has turned into the pause's sentence,
// shares the toast of a refused change, so that one request gives one toast. Every other message is
// drawn as it is, also while changes are paused: it may tell what of a bulk or a job was done.
export function toastError(message: string): void {
  if (message === i18n.t("common.updating.general", { ns: "common" })) {
    toastUpdating(message);
    return;
  }
  toast.error(createElement("span", { role: "alert", className: CLAMP }, message), {
    duration: ERROR_TOAST_MS,
  });
}

// toastSuccessWithAction is a success toast with one button, such as "Rotate
// join token" after a revoke. A person needs time to read the message and then
// decide to press it, so it stays as long as an error does.
export function toastSuccessWithAction(message: string, label: string, onClick: () => void): void {
  toast.success(createElement("span", { role: "status", className: CLAMP }, message), {
    duration: ERROR_TOAST_MS,
    action: { label, onClick },
  });
}

// toastErrorWithAction is an error toast with one button, such as "Details" on
// a bulk action that partly failed. It stays as long as any error does.
export function toastErrorWithAction(message: string, label: string, onClick: () => void): void {
  toast.error(createElement("span", { role: "alert", className: CLAMP }, message), {
    duration: ERROR_TOAST_MS,
    action: { label, onClick },
  });
}

// toastInfoWithAction is a neutral toast with one button, such as "Details" on a bulk action
// some of which got no answer.
export function toastInfoWithAction(message: string, label: string, onClick: () => void): void {
  toast.info(createElement("span", { role: "status", className: CLAMP }, message), {
    duration: ERROR_TOAST_MS,
    action: { label, onClick },
  });
}

// toastInfo is a neutral message the person needs time to read, such as why an
// action is unavailable (D-19). It stays as long as an error does unless the
// caller gives a shorter time, as a notice that needs no decision does.
export function toastInfo(message: string, durationMs: number = ERROR_TOAST_MS): void {
  toast.info(createElement("span", { role: "status", className: CLAMP }, message), {
    duration: durationMs,
  });
}
