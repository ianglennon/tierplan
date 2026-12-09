// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useRef } from "react";

import { useDeleteVulnIgnore, type VulnIgnore } from "@/api/vuln-ignores";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog";
import { useT } from "@/i18n/use-t";

interface RemoveIgnoreDialogProps {
  // The ignore to remove. Null while no confirmation is open.
  ignore: VulnIgnore | null;
  onOpenChange: (open: boolean) => void;
  // Called when the dialog has closed and focus is to go back to the control that opened it.
  onClosed?: () => void;
}

// RemoveIgnoreDialog is "Remove this ignore?" (D-13). Removing deletes one stored row, and what it
// hid shows again; it is undone by adding the ignore again, so the confirmation is not type-to-
// confirm. "Keep ignore" is the dismiss and sends nothing. The toasts belong to the mutation: the
// confirmation closes as soon as it is pressed.
export function RemoveIgnoreDialog({ ignore, onOpenChange, onClosed }: RemoveIgnoreDialogProps) {
  const t = useT();
  const remove = useDeleteVulnIgnore();
  // The words stay while the dialog fades out, after the parent has let go of the ignore.
  const shown = useRef(ignore);
  if (ignore) shown.current = ignore;
  return (
    <AlertDialog open={ignore !== null} onOpenChange={onOpenChange}>
      <AlertDialogContent
        onCloseAutoFocus={(event) => {
          if (onClosed) {
            event.preventDefault();
            onClosed();
          }
        }}
      >
        <AlertDialogHeader>
          <AlertDialogTitle>{t("vulns.ignore.removeTitle")}</AlertDialogTitle>
          <AlertDialogDescription className="break-words">
            {t("vulns.ignore.removeBody", { id: shown.current?.vulnId ?? "" })}
          </AlertDialogDescription>
        </AlertDialogHeader>
        <AlertDialogFooter>
          <AlertDialogCancel>{t("vulns.ignore.keep")}</AlertDialogCancel>
          <AlertDialogAction
            variant="destructive"
            onClick={() => {
              if (ignore) remove.mutate(ignore);
            }}
          >
            {t("vulns.ignore.remove")}
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  );
}
