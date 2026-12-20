// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQueryClient } from "@tanstack/react-query";
import { useRef, useState } from "react";

import { deleteServiceAccount, serviceAccountsQuery } from "@/api/service-accounts";
import { Alert, AlertDescription } from "@/components/ui/alert";
import {
  AlertDialog,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog";
import { Button } from "@/components/ui/button";
import { Spinner } from "@/components/ui/spinner";
import { useT } from "@/i18n/use-t";
import { toastSuccess } from "@/lib/toast";

// 44px targets under 768px (D-64), the dense 32px size from there up.
const TOUCH_HEIGHT = "h-11 md:h-8";

interface DeleteServiceAccountDialogProps {
  // The account to delete, or null while the dialog is closed. liveTokens is how many of its
  // tokens work now, so the admin is told before pressing the button.
  account: { id: string; name: string; liveTokens: number } | null;
  onClose: () => void;
  // Called once the account is deleted.
  onDone: () => void;
}

// DeleteServiceAccountDialog is "Delete {name}?" (D-12, D-13, UI-SPEC G). Deleting cannot be
// undone: the tokens are revoked for good and the name stays reserved. There is no ownership
// step, because a service account owns nothing, and no last-admin guard, because it is never an
// admin. It cannot be dismissed while the request is in flight, and a refusal stays inside the
// dialog, with the lists read again. Focus starts on Keep service account.
export function DeleteServiceAccountDialog({
  account,
  onClose,
  onDone,
}: DeleteServiceAccountDialogProps) {
  const t = useT();
  const queryClient = useQueryClient();
  const [pending, setPending] = useState(false);
  const [error, setError] = useState<string | null>(null);
  // A second click can land before the pending state has rendered.
  const inFlight = useRef(false);
  const name = account?.name ?? "";
  const liveTokens = account?.liveTokens ?? 0;

  async function remove() {
    if (!account || inFlight.current) return;
    inFlight.current = true;
    setPending(true);
    setError(null);
    try {
      const result = await deleteServiceAccount(account.id);
      if (result.kind === "ok") {
        toastSuccess(t("serviceAccounts.account.toast.deleted", { name }));
        onDone();
      } else if (result.kind === "gone") {
        setError(t("serviceAccounts.tokens.accountGone", { name }));
      } else {
        setError(t("serviceAccounts.account.errors.deleteFailed", { name }));
      }
      // What the screen holds may be out of date, whatever the answer was.
      void queryClient.invalidateQueries({ queryKey: serviceAccountsQuery.queryKey });
    } finally {
      inFlight.current = false;
      setPending(false);
    }
  }

  function change(open: boolean) {
    if (open || pending) return;
    setError(null);
    onClose();
  }

  return (
    <AlertDialog open={account !== null} onOpenChange={change}>
      <AlertDialogContent className="max-h-[calc(100dvh-2rem)] overflow-y-auto">
        <AlertDialogHeader>
          {/* A long name wraps rather than running off the dialog. */}
          <AlertDialogTitle className="break-words">
            {t("serviceAccounts.delete.title", { name })}
          </AlertDialogTitle>
          <AlertDialogDescription className="break-words">
            {t("serviceAccounts.delete.body", { name })}
          </AlertDialogDescription>
        </AlertDialogHeader>
        {liveTokens > 0 ? (
          <Alert role="status">
            <AlertDescription className="break-words">
              {t("serviceAccounts.delete.liveTokens", { count: liveTokens })}
            </AlertDescription>
          </Alert>
        ) : null}
        {error ? (
          <Alert variant="destructive" role="alert">
            <AlertDescription className="break-words">{error}</AlertDescription>
          </Alert>
        ) : null}
        <AlertDialogFooter>
          {/* Radix focuses the Cancel button when the dialog opens. */}
          <AlertDialogCancel disabled={pending} className={TOUCH_HEIGHT}>
            {t("serviceAccounts.delete.keep")}
          </AlertDialogCancel>
          <Button
            type="button"
            disabled={pending}
            className={`${TOUCH_HEIGHT} bg-destructive-fill text-white hover:bg-destructive-fill/90`}
            onClick={() => void remove()}
          >
            {pending ? (
              <>
                <Spinner aria-hidden="true" />
                {t("serviceAccounts.delete.pending")}
              </>
            ) : (
              t("serviceAccounts.delete.confirm")
            )}
          </Button>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  );
}
