// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Braces, TriangleAlert } from "lucide-react";
import { useEffect, useId, useRef, useState } from "react";

import { type UserAccess, userAccessQuery } from "@/api/grants";
import {
  createServiceAccountToken,
  revokeServiceAccountToken,
  rotateServiceAccountToken,
  ServiceAccountNotFoundError,
  serviceAccountQuery,
  serviceAccountsQuery,
  serviceAccountTokensQuery,
} from "@/api/service-accounts";
import type { TokenInfo } from "@/api/tokens";
import { TOKEN_WARNINGS_KEY } from "@/api/warnings";
import { NeedsTooltip } from "@/components/needs-tooltip";
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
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
import { TokenRotateForm } from "@/features/account/token-rotate-form";
import type { TokenEnvironments, TokenSource } from "@/features/account/token-source";
import { RevokeTokenDialog } from "@/features/account/tokens-dialog";
import { TokensTable } from "@/features/account/tokens-table";
import { SettingsCard } from "@/features/environments/settings-card";
import { useT } from "@/i18n/use-t";

// 44px targets under 768px (D-64), the dense 32px size from there up.
const TOUCH_HEIGHT = "h-11 md:h-8";

type Translate = (key: string, options?: Record<string, unknown>) => string;

// serviceAccountTokenSource is where the shared token views read and change one service
// account's tokens (D-21, UI-SPEC F): its own list, create, rotate and revoke routes, the
// environments the account itself can see now (the same answer as the Access card, not the
// admin's), the strings that name the account, and the show-once row that says whose token it is.
// The views keep their layout, controls, validation and focus order.
export function serviceAccountTokenSource(
  id: string,
  name: string,
  t: Translate,
  onAccountDisabled?: () => void,
): TokenSource {
  const named = (key: string) => t(`serviceAccounts.tokens.${key}`, { name });
  return {
    listQuery: serviceAccountTokensQuery(id),
    create: (body) => createServiceAccountToken(id, body),
    rotate: (tokenId, body) => rotateServiceAccountToken(id, tokenId, body),
    revoke: (tokenId) => revokeServiceAccountToken(id, tokenId),
    environmentsQuery: {
      ...userAccessQuery(id),
      select: (access: UserAccess): TokenEnvironments => ({
        items: (access.environments ?? []).map((env) => ({ id: env.envId, name: env.envName })),
      }),
    },
    copy: {
      description: named("description"),
      ownerNote: named("ownerNote"),
      accountNote: named("accountNote"),
      readDescription: named("modeRead.description"),
      writeDescription: named("modeWrite.description"),
      envAll: named("environments.all"),
      envNoneVisible: named("environments.noneVisible"),
      envLoadFailed: named("environments.loadFailed"),
      passwordLabel: named("passwordLabel"),
      passwordHelpCreate: named("passwordHelperCreate"),
      passwordHelpRotate: named("passwordHelperRotate"),
      accountDisabled: named("accountDisabled"),
      accountGone: named("accountGone"),
    },
    summaryRows: [{ label: named("summaryLabel"), value: name }],
    ...(onAccountDisabled ? { onAccountDisabled } : {}),
  };
}

// The create view, the rotate view and the show-once panel are views of one dialog, never nested
// dialogs: a modal on a modal fights the focus trap that Copy relies on. The list is the card
// itself, so it is not a view here.
type View = "closed" | "create" | "rotate" | "created";

// What the show-once panel needs. The secret lives here, in component state, until Done or until
// the dialog closes.
interface Created {
  token: TokenInfo;
  secret: string;
  kind: "created" | "rotated";
  // For a rotation: when the old secret stops working.
  previousUntil?: string;
}

// Where focus goes once the dialog has closed: the row's Rotate button for a token that was being
// rotated, otherwise Create token.
interface FocusRequest {
  rotateId?: string;
}

interface ServiceAccountTokensCardProps {
  account: { id: string; name: string; status: "active" | "disabled" };
  // Called when the server says the account is disabled, so the page reads it again.
  onAccountDisabled: () => void;
}

// ServiceAccountTokensCard is the API tokens card of the service-account page (D-14, D-19, D-21,
// UI-SPEC E): the account's live tokens inline, with Create token in the footer and Rotate and
// Revoke on each row. An instance admin acts for the account; the views are the Phase 40/41 ones.
export function ServiceAccountTokensCard({
  account,
  onAccountDisabled,
}: ServiceAccountTokensCardProps) {
  const t = useT();
  const queryClient = useQueryClient();
  const noticeId = useId();
  const { id, name } = account;
  const source = serviceAccountTokenSource(id, name, t, onAccountDisabled);
  const accountDisabled = account.status === "disabled";

  const query = useQuery(serviceAccountTokensQuery(id));
  const access = useQuery(userAccessQuery(id));
  const [view, setView] = useState<View>("closed");
  const [created, setCreated] = useState<Created | null>(null);
  const [creating, setCreating] = useState(false);
  const [rotateToken, setRotateToken] = useState<TokenInfo | null>(null);
  const [rotatePending, setRotatePending] = useState(false);
  const [revoking, setRevoking] = useState<TokenInfo | null>(null);
  const focusRequest = useRef<FocusRequest | null>(null);
  const rotateButtons = useRef(new Map<string, HTMLButtonElement>());
  const createRef = useRef<HTMLButtonElement>(null);

  const data = query.data;
  const tokens = data?.tokens ?? [];
  const gone = query.error instanceof ServiceAccountNotFoundError;
  const failed = query.isError && !data && !gone;
  const tokensOn = data?.apiTokensEnabled ?? true;
  const writesOn = data?.apiTokenWritesEnabled ?? true;
  const overlapSeconds = data?.rotationOverlapSeconds;
  // A disabled account takes no new secret; the button stays in the tab order with its reason.
  const available = !!data && !failed && !gone && tokensOn;
  // Esc, an outside click and Close are inert while a request runs and while the secret is on
  // screen: it cannot be shown again.
  const locked = creating || rotatePending || view === "created";
  const noAccess =
    !!access.data &&
    (access.data.environments ?? []).length === 0 &&
    (access.data.grants ?? []).length === 0;

  // A token change moves the live-token count that the account's detail row and the list row
  // carry, and the Disable and Delete dialogs warn from that row. The token list's key sits under
  // the account's, so refreshing the account does not reach it from this side: name all three.
  const refresh = () => {
    void queryClient.invalidateQueries({ queryKey: source.listQuery.queryKey });
    void queryClient.invalidateQueries({ queryKey: serviceAccountQuery(id).queryKey, exact: true });
    void queryClient.invalidateQueries({ queryKey: serviceAccountsQuery.queryKey, exact: true });
    // The bell lists these tokens for an admin: it reads again, so a fixed one leaves it at once.
    void queryClient.invalidateQueries({ queryKey: TOKEN_WARNINGS_KEY });
  };

  // Focus goes where the request says, once the list has been read again, so a row that has gone
  // does not get it.
  function applyFocus(): boolean {
    const request = focusRequest.current;
    if (!request || query.isFetching) return false;
    focusRequest.current = null;
    const rotate = request.rotateId ? rotateButtons.current.get(request.rotateId) : undefined;
    if (rotate && !rotate.disabled) {
      rotate.focus();
      return true;
    }
    createRef.current?.focus();
    return true;
  }

  // biome-ignore lint/correctness/useExhaustiveDependencies: the settled list is the trigger
  useEffect(() => {
    if (view === "closed") applyFocus();
  }, [view, query.isFetching, data]);

  function close(rotateId?: string) {
    focusRequest.current = rotateId ? { rotateId } : {};
    setView("closed");
    // Closing drops the draft and the secret.
    setCreated(null);
    setRotateToken(null);
    setCreating(false);
    setRotatePending(false);
  }

  function setRotateButton(tokenId: string, button: HTMLButtonElement | null) {
    if (button) rotateButtons.current.set(tokenId, button);
    else rotateButtons.current.delete(tokenId);
  }

  let title = t("serviceAccounts.tokens.create.title", { name });
  let description = t("serviceAccounts.tokens.create.description");
  const rotated = created?.kind === "rotated";
  if (view === "rotate") {
    title = t("tokens.rotate.title", { name: rotateToken?.name ?? "" });
    description = t("tokens.rotate.body");
  } else if (view === "created") {
    title = rotated ? t("tokens.created.rotated.title") : t("tokens.created.title");
    description = rotated ? t("tokens.created.rotated.body") : t("tokens.created.body");
  }

  const createButton = (
    <Button
      ref={createRef}
      type="button"
      className={TOUCH_HEIGHT}
      disabled={!available}
      onClick={() => setView("create")}
    >
      {t("tokens.createButton")}
    </Button>
  );

  return (
    <SettingsCard title={t("serviceAccounts.page.cards.tokens")} id="tokens">
      <p className="text-sm break-words text-muted-foreground">{source.copy?.description}</p>
      <p className="text-xs break-words text-muted-foreground">{source.copy?.ownerNote}</p>
      {data && !data.apiTokensEnabled ? (
        <Alert variant="warning">
          <TriangleAlert aria-hidden="true" />
          <AlertTitle>{t("tokens.off.title")}</AlertTitle>
          <AlertDescription>{t("tokens.off.body")}</AlertDescription>
        </Alert>
      ) : null}
      {/* Only while API tokens are on: when they are off that notice already says no token works. */}
      {data?.apiTokensEnabled && !writesOn ? (
        <Alert variant="warning">
          <TriangleAlert aria-hidden="true" />
          <AlertTitle>{t("tokens.writesOff.title")}</AlertTitle>
          <AlertDescription>{t("tokens.writesOff.body")}</AlertDescription>
        </Alert>
      ) : null}
      {accountDisabled ? (
        <Alert variant="warning" id={noticeId}>
          <TriangleAlert aria-hidden="true" />
          <AlertTitle className="break-words">
            {t("serviceAccounts.tokens.disabled.title", { name })}
          </AlertTitle>
          <AlertDescription>{t("serviceAccounts.tokens.disabled.body")}</AlertDescription>
        </Alert>
      ) : null}
      {gone ? (
        <Alert variant="destructive" role="alert">
          <AlertDescription className="break-words">
            {t("serviceAccounts.tokens.accountGone", { name })}
          </AlertDescription>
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
      ) : null}
      {noAccess ? (
        <p className="text-sm break-words text-muted-foreground">
          {t("serviceAccounts.tokens.noAccess", { name })}
        </p>
      ) : null}
      {gone ? null : data && tokens.length === 0 ? (
        <div className="rounded-xl ring-1 ring-foreground/10">
          <Empty>
            <EmptyHeader>
              <EmptyMedia variant="icon">
                <Braces aria-hidden="true" />
              </EmptyMedia>
              <EmptyTitle>{t("tokens.empty.title")}</EmptyTitle>
              <EmptyDescription className="break-words">
                {t("serviceAccounts.tokens.emptyBody", { name })}
              </EmptyDescription>
            </EmptyHeader>
          </Empty>
        </div>
      ) : failed ? null : (
        <>
          {query.isPending ? (
            <span role="status" className="sr-only">
              {t("tokens.loading")}
            </span>
          ) : null}
          <TokensTable
            tokens={data ? tokens : undefined}
            loading={query.isPending}
            apiTokensEnabled={tokensOn}
            writesEnabled={writesOn}
            busy={revoking !== null || accountDisabled}
            {...(accountDisabled ? { rotateDescribedBy: noticeId } : {})}
            rotateRef={setRotateButton}
            onRotate={(token) => {
              setRotateToken(token);
              setView("rotate");
            }}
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
      <p className="text-xs break-words text-muted-foreground">{source.copy?.accountNote}</p>
      <div className="flex flex-wrap items-center gap-3">
        <NeedsTooltip
          reason={
            available && accountDisabled
              ? t("serviceAccounts.tokens.enableFirst", { name })
              : undefined
          }
        >
          {createButton}
        </NeedsTooltip>
      </div>
      <Dialog
        open={view !== "closed"}
        onOpenChange={(next) => {
          if (next || locked) return;
          close(view === "rotate" ? rotateToken?.id : undefined);
        }}
      >
        <DialogContent
          className="max-h-[90svh] overflow-y-auto sm:max-w-240"
          showCloseButton={false}
          onEscapeKeyDown={(event) => {
            if (locked) event.preventDefault();
          }}
          onInteractOutside={(event) => {
            if (locked) event.preventDefault();
          }}
          onCloseAutoFocus={(event) => {
            // There is no trigger to give focus back to: the request names the control.
            event.preventDefault();
            applyFocus();
          }}
        >
          <DialogHeader>
            {/* wrap-anywhere, not break-words: only anywhere lowers the title's min-content, so a
                32-character name with no break point cannot widen the dialog past a 320px screen. */}
            <DialogTitle className="wrap-anywhere">{title}</DialogTitle>
            <DialogDescription className="wrap-anywhere">{description}</DialogDescription>
          </DialogHeader>
          {view === "create" ? (
            <TokenCreateForm
              source={source}
              writesEnabled={writesOn}
              onPendingChange={setCreating}
              onCancel={() => close()}
              onDisabled={() => {
                // The switch went off since the list loaded: the card says so.
                refresh();
                close();
              }}
              onCreated={(token, secret) => {
                setCreated({ token, secret, kind: "created" });
                setView("created");
                refresh();
              }}
            />
          ) : null}
          {view === "rotate" && rotateToken ? (
            <TokenRotateForm
              key={rotateToken.id}
              source={source}
              token={rotateToken}
              writesEnabled={writesOn}
              {...(overlapSeconds !== undefined ? { overlapSeconds } : {})}
              onPendingChange={setRotatePending}
              onRefetch={refresh}
              onDiscard={() => {
                // A request in flight cannot be discarded.
                if (rotatePending) return;
                close(rotateToken.id);
              }}
              onRotated={({ token, secret, previousUntil }) => {
                setCreated({
                  token,
                  secret,
                  kind: "rotated",
                  ...(previousUntil ? { previousUntil } : {}),
                });
                setView("created");
                refresh();
              }}
            />
          ) : null}
          {view === "created" && created ? (
            <TokenCreatedPanel
              source={source}
              token={created.token}
              secret={created.secret}
              kind={created.kind}
              {...(created.previousUntil ? { previousUntil: created.previousUntil } : {})}
              onDone={() => close(created.kind === "rotated" ? created.token.id : undefined)}
            />
          ) : null}
        </DialogContent>
      </Dialog>
      <RevokeTokenDialog
        source={source}
        token={revoking}
        onClose={() => setRevoking(null)}
        onDone={() => {
          setRevoking(null);
          refresh();
        }}
        // The revoked row is gone, so focus goes to Create token.
        restoreFocus={() => createRef.current?.focus()}
      />
    </SettingsCard>
  );
}
