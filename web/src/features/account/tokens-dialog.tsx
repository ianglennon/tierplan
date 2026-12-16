// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Braces, TriangleAlert } from "lucide-react";
import { type RefObject, useEffect, useRef, useState } from "react";

import { myTokensQuery, revokeMyToken, type TokenInfo } from "@/api/tokens";
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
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
import {
  Dialog,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import {
  Empty,
  EmptyDescription,
  EmptyHeader,
  EmptyMedia,
  EmptyTitle,
} from "@/components/ui/empty";
import { Spinner } from "@/components/ui/spinner";
import { TokenCreateForm } from "@/features/account/token-create-form";
import { TokenCreatedPanel } from "@/features/account/token-created-panel";
import { TokensTable } from "@/features/account/tokens-table";
import { useT } from "@/i18n/use-t";
import { toastSuccess } from "@/lib/toast";

// 44px targets under 768px (D-64), the dense 32px size from there up.
const TOUCH_HEIGHT = "h-11 md:h-8";

// The create form and the show-once panel are views of this same dialog, not
// nested dialogs: a modal on a modal fights the focus trap that Copy relies on.
type View = "list" | "create" | "created";

// What the show-once panel needs. The secret lives here, in component state,
// until Done or until the dialog closes.
interface Created {
  token: TokenInfo;
  secret: string;
}

interface RevokeTokenDialogProps {
  // The token being revoked; absent while the confirmation is closed.
  token: TokenInfo | null;
  onClose: () => void;
  onDone: () => void;
  // Where focus goes once the row is gone.
  restoreFocus: () => void;
}

// RevokeTokenDialog is "Revoke {name}?". Nothing happens until the button is
// pressed, it cannot be dismissed while the request is in flight, and a failure
// stays inside it. A token that is already gone counts as revoked.
function RevokeTokenDialog({ token, onClose, onDone, restoreFocus }: RevokeTokenDialogProps) {
  const t = useT();
  const [pending, setPending] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const inFlight = useRef(false);

  async function revoke() {
    if (!token || inFlight.current) return;
    inFlight.current = true;
    setPending(true);
    setError(null);
    try {
      const result = await revokeMyToken(token.id);
      if (result.kind === "ok") {
        toastSuccess(t("tokens.revoke.done"));
        onDone();
        return;
      }
      setError(t("tokens.revoke.failed"));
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

  return (
    <AlertDialog open={token !== null} onOpenChange={change}>
      <AlertDialogContent
        onCloseAutoFocus={(event) => {
          event.preventDefault();
          restoreFocus();
        }}
      >
        <AlertDialogHeader>
          <AlertDialogTitle className="break-words">
            {t("tokens.revoke.title", { name: token?.name ?? "" })}
          </AlertDialogTitle>
          <AlertDialogDescription>{t("tokens.revoke.body")}</AlertDialogDescription>
        </AlertDialogHeader>
        {error ? (
          <Alert variant="destructive" role="alert">
            <AlertDescription>{error}</AlertDescription>
          </Alert>
        ) : null}
        <AlertDialogFooter>
          {/* Radix focuses the Cancel button when the dialog opens. */}
          <AlertDialogCancel disabled={pending} className={TOUCH_HEIGHT}>
            {t("tokens.revoke.cancel")}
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
                {t("tokens.revoke.pending")}
              </>
            ) : (
              t("tokens.revoke.confirm")
            )}
          </Button>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  );
}

interface TokensDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  // Where focus goes when the dialog closes: the control that opened it. The
  // menu item that did is gone by then, so Radix cannot find its own way back.
  returnFocusRef?: RefObject<HTMLElement | null>;
}

// TokensDialog is "API tokens" from the user menu (D-17): the signed-in user's
// own read-only tokens with Revoke for each, and the notices that say why one may
// not work. It reads the switch from the list response, so it needs no settings
// permission to know API tokens are off.
export function TokensDialog({ open, onOpenChange, returnFocusRef }: TokensDialogProps) {
  const t = useT();
  const queryClient = useQueryClient();
  const query = useQuery({ ...myTokensQuery, enabled: open });
  const [view, setView] = useState<View>("list");
  const [created, setCreated] = useState<Created | null>(null);
  const [creating, setCreating] = useState(false);
  // Set when the list comes back from the create or created view, so focus goes
  // to Create token once it is on screen again.
  const focusCreate = useRef(false);
  const [revoking, setRevoking] = useState<TokenInfo | null>(null);
  const createRef = useRef<HTMLButtonElement>(null);
  const closeRef = useRef<HTMLButtonElement>(null);

  const data = query.data;
  const tokens = data?.tokens ?? [];
  const failed = query.isError && !data;
  const enabled = data?.apiTokensEnabled ?? true;
  const writesEnabled = data?.apiTokenWritesEnabled ?? true;
  const canCreate = !!data && !failed && enabled;

  const refresh = () => void queryClient.invalidateQueries({ queryKey: myTokensQuery.queryKey });

  // Closing the dialog drops the draft and the secret.
  useEffect(() => {
    if (open) return;
    setView("list");
    setCreated(null);
    setCreating(false);
  }, [open]);

  useEffect(() => {
    if (view !== "list" || !focusCreate.current) return;
    focusCreate.current = false;
    (canCreate ? createRef.current : closeRef.current)?.focus();
  }, [view, canCreate]);

  function backToList() {
    focusCreate.current = true;
    setCreated(null);
    setView("list");
  }

  function restoreFocus() {
    // The revoked row is gone, so focus goes to Create token, or to Close while
    // that is not available.
    const target = canCreate ? createRef.current : closeRef.current;
    target?.focus();
  }

  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        // A request in flight and the show-once panel are not dismissed by
        // Esc, a click outside or Close: the secret cannot be shown again.
        if (!next && (creating || view === "created")) return;
        onOpenChange(next);
      }}
    >
      <DialogContent
        className="max-h-[90svh] overflow-y-auto sm:max-w-240"
        showCloseButton={false}
        onEscapeKeyDown={(event) => {
          if (creating || view === "created") event.preventDefault();
        }}
        onInteractOutside={(event) => {
          if (creating || view === "created") event.preventDefault();
        }}
        onCloseAutoFocus={(event) => {
          if (!returnFocusRef?.current) return;
          event.preventDefault();
          returnFocusRef.current.focus();
        }}
      >
        <DialogHeader>
          <DialogTitle>
            {view === "create"
              ? t("tokens.create.title")
              : view === "created"
                ? t("tokens.created.title")
                : t("tokens.title")}
          </DialogTitle>
          <DialogDescription>
            {view === "create"
              ? t("tokens.create.body")
              : view === "created"
                ? t("tokens.created.body")
                : t("tokens.body")}
          </DialogDescription>
        </DialogHeader>
        {view === "create" ? (
          <TokenCreateForm
            writesEnabled={writesEnabled}
            onPendingChange={setCreating}
            onCancel={backToList}
            onDisabled={() => {
              // The switch went off since the list loaded: the list says so.
              refresh();
              backToList();
            }}
            onCreated={(token, secret) => {
              setCreated({ token, secret });
              setView("created");
              refresh();
            }}
          />
        ) : null}
        {view === "created" && created ? (
          <TokenCreatedPanel token={created.token} secret={created.secret} onDone={backToList} />
        ) : null}
        {view === "list" ? (
          <>
            {data && !data.apiTokensEnabled ? (
              <Alert variant="warning">
                <TriangleAlert aria-hidden="true" />
                <AlertTitle>{t("tokens.off.title")}</AlertTitle>
                <AlertDescription>{t("tokens.off.body")}</AlertDescription>
              </Alert>
            ) : null}
            {/* Only while API tokens are on: when they are off that notice already says no token works. */}
            {data?.apiTokensEnabled && !writesEnabled ? (
              <Alert variant="warning">
                <TriangleAlert aria-hidden="true" />
                <AlertTitle>{t("tokens.writesOff.title")}</AlertTitle>
                <AlertDescription>{t("tokens.writesOff.body")}</AlertDescription>
              </Alert>
            ) : null}
            {failed ? (
              <Alert variant="destructive">
                <AlertTitle>{t("tokens.loadFailed")}</AlertTitle>
                <AlertDescription className="flex flex-wrap items-center gap-3">
                  <span>{t("tokens.loadFailedBody")}</span>
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    className="max-md:h-11"
                    disabled={query.isFetching}
                    onClick={() => void query.refetch()}
                  >
                    {query.isFetching ? <Spinner aria-hidden="true" /> : null}
                    {t("tokens.retry")}
                  </Button>
                </AlertDescription>
              </Alert>
            ) : data && tokens.length === 0 ? (
              <div className="rounded-xl ring-1 ring-foreground/10">
                <Empty>
                  <EmptyHeader>
                    <EmptyMedia variant="icon">
                      <Braces aria-hidden="true" />
                    </EmptyMedia>
                    <EmptyTitle>{t("tokens.empty.title")}</EmptyTitle>
                    <EmptyDescription>{t("tokens.empty.body")}</EmptyDescription>
                  </EmptyHeader>
                </Empty>
              </div>
            ) : (
              <>
                {query.isPending ? (
                  <span role="status" className="sr-only">
                    {t("tokens.loading")}
                  </span>
                ) : null}
                <TokensTable
                  tokens={data ? tokens : undefined}
                  loading={query.isPending}
                  apiTokensEnabled={enabled}
                  writesEnabled={writesEnabled}
                  renderAction={(token) => (
                    <Button
                      type="button"
                      variant="outline"
                      size="sm"
                      className="max-md:h-11"
                      disabled={revoking !== null}
                      aria-label={t("tokens.revoke.label", { name: token.name })}
                      onClick={() => setRevoking(token)}
                    >
                      {t("tokens.revoke.button")}
                    </Button>
                  )}
                />
              </>
            )}
            <p className="text-xs text-muted-foreground">{t("tokens.accountNote")}</p>
          </>
        ) : null}
        {view === "list" ? (
          <DialogFooter>
            <Button
              ref={createRef}
              type="button"
              className={TOUCH_HEIGHT}
              disabled={!canCreate}
              onClick={() => setView("create")}
            >
              {t("tokens.createButton")}
            </Button>
            <DialogClose asChild>
              <Button ref={closeRef} type="button" variant="outline" className={TOUCH_HEIGHT}>
                {t("tokens.close")}
              </Button>
            </DialogClose>
          </DialogFooter>
        ) : null}
        <RevokeTokenDialog
          token={revoking}
          onClose={() => setRevoking(null)}
          onDone={() => {
            setRevoking(null);
            refresh();
          }}
          restoreFocus={restoreFocus}
        />
      </DialogContent>
    </Dialog>
  );
}
