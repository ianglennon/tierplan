// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQueryClient } from "@tanstack/react-query";
import { useRef, useState } from "react";

import { type AdminToken, adminRevokeToken } from "@/api/tokens";
import { TOKEN_WARNINGS_KEY } from "@/api/warnings";
import { useNow } from "@/components/relative-time";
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
import { formatRelative } from "@/lib/format";
import { toastInfo, toastSuccess } from "@/lib/toast";

// 44px targets under 768px, the dense 32px size from there up.
const TOUCH_HEIGHT = "h-11 md:h-8";

// What the dialog tells the table when it has closed because the token is gone.
export type AdminRevokeOutcome = "revoked" | "gone";

interface AdminRevokeTokenDialogProps {
  // The token being revoked; absent while the confirmation is closed.
  token: AdminToken | null;
  // Cancelled: Keep token, Esc or a click outside, none of which works while the request runs.
  onClose: () => void;
  // The token is gone, by this request or before it. The lists have been asked again by now.
  onDone: (outcome: AdminRevokeOutcome) => void;
  // Radix's own return of focus, for the table to take over.
  onCloseAutoFocus: (event: Event) => void;
}

// AdminRevokeTokenDialog is "Revoke {name}?" for a token that belongs to somebody else. It names the
// token and its owner and says what the token reaches, because a phone hides those columns. There is
// no password and no reason: the admin has one press to confirm. Nothing closes it while the request
// runs, a failure stays inside it, and a token that is already gone closes it with a notice.
export function AdminRevokeTokenDialog({
  token,
  onClose,
  onDone,
  onCloseAutoFocus,
}: AdminRevokeTokenDialogProps) {
  const t = useT();
  const now = useNow();
  const queryClient = useQueryClient();
  const [pending, setPending] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const inFlight = useRef(false);
  // The text stays while the dialog closes, so it does not empty in front of the person.
  const shown = useRef<AdminToken | null>(null);
  if (token) shown.current = token;
  const current = token ?? shown.current;

  // The admin list, the owner's own list, the service accounts' live-token counts and the bell.
  function refresh() {
    void queryClient.invalidateQueries({ queryKey: ["tokens", "admin"] });
    void queryClient.invalidateQueries({ queryKey: ["tokens", "mine"] });
    void queryClient.invalidateQueries({ queryKey: ["service-accounts"] });
    void queryClient.invalidateQueries({ queryKey: TOKEN_WARNINGS_KEY });
  }

  async function revoke() {
    if (!token || inFlight.current) return;
    inFlight.current = true;
    setPending(true);
    setError(null);
    try {
      const result = await adminRevokeToken(token.id);
      if (result.kind === "ok") {
        toastSuccess(t("tokens.revoke.done"));
        refresh();
        onDone("revoked");
      } else if (result.kind === "gone") {
        toastInfo(t("adminTokens.revoke.gone"));
        refresh();
        onDone("gone");
      } else {
        setError(
          result.kind === "unreachable"
            ? t("common.errors.unreachable")
            : t("adminTokens.revoke.failed"),
        );
      }
    } finally {
      inFlight.current = false;
      setPending(false);
    }
  }

  function change(next: boolean) {
    if (next || pending) return;
    setError(null);
    onClose();
  }

  let access = "";
  let environments = "";
  let when = "";
  if (current) {
    access = t(current.mode === "write" ? "tokens.mode.write" : "tokens.mode.read");
    environments =
      current.envScope === "all"
        ? t("adminTokens.revoke.environmentsAll")
        : t("adminTokens.revoke.environments", { count: current.envs?.length ?? 0 });
    when =
      (current.lastUsedAt ? formatRelative(current.lastUsedAt, new Date(now), t) : "") ||
      t("adminTokens.revoke.never");
  }
  const service = current?.owner.kind === "service";

  return (
    <AlertDialog open={token !== null} onOpenChange={change}>
      <AlertDialogContent
        // Esc and an outside click are inert while the request runs, as the buttons are.
        onEscapeKeyDown={(event) => {
          if (pending) event.preventDefault();
        }}
        onCloseAutoFocus={onCloseAutoFocus}
      >
        <AlertDialogHeader>
          {/* wrap-anywhere, not break-words: only anywhere lowers the title's min-content, so a
              64-character name with no break point cannot widen the dialog past a 320px screen. */}
          <AlertDialogTitle className="wrap-anywhere">
            {t("adminTokens.revoke.title", { name: current?.name ?? "" })}
          </AlertDialogTitle>
          <AlertDialogDescription className="wrap-anywhere">
            {t(service ? "adminTokens.revoke.bodyService" : "adminTokens.revoke.bodyUser", {
              owner: current?.owner.name ?? "",
            })}
          </AlertDialogDescription>
          <p className="text-xs text-muted-foreground wrap-anywhere">
            {t("adminTokens.revoke.summary", { access, environments, when })}
          </p>
        </AlertDialogHeader>
        {error ? (
          <Alert variant="destructive" role="alert">
            <AlertDescription>{error}</AlertDescription>
          </Alert>
        ) : null}
        <AlertDialogFooter>
          {/* Radix focuses the Cancel button when the dialog opens. */}
          <AlertDialogCancel disabled={pending} className={TOUCH_HEIGHT}>
            {t("adminTokens.revoke.cancel")}
          </AlertDialogCancel>
          <Button
            type="button"
            variant="destructive"
            disabled={pending}
            className={TOUCH_HEIGHT}
            onClick={() => void revoke()}
          >
            {pending ? (
              <>
                <Spinner aria-hidden="true" />
                {t("adminTokens.revoke.pending")}
              </>
            ) : (
              t("adminTokens.revoke.confirm")
            )}
          </Button>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  );
}
