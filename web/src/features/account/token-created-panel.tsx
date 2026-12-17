// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { TriangleAlert } from "lucide-react";
import { Fragment, useEffect, useRef } from "react";

import type { TokenInfo } from "@/api/tokens";
import { CopyableCode } from "@/components/copyable-code";
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { DialogFooter } from "@/components/ui/dialog";
import { useT } from "@/i18n/use-t";
import { formatClock } from "@/lib/format";
import { environmentsText } from "./token-scope-text";
import { selfTokenSource, type TokenSource } from "./token-source";

interface TokenCreatedPanelProps {
  token: TokenInfo;
  // The whole token, shown once. It lives in the dialog's component state until
  // Done and is never stored anywhere else.
  secret: string;
  // created (the default) or rotated: the warning, the copy label and the rows follow it.
  kind?: "created" | "rotated";
  // For a rotation: when the old secret stops working. Absent when it stopped at once.
  previousUntil?: string;
  onDone: () => void;
  // Whose token this is; its summary rows come first in the list. The signed-in user's own by default.
  source?: TokenSource;
}

// TokenCreatedPanel shows the new token, or the new secret of a rotated one, once. The secret is
// whole and unmasked so it can be read and selected; there is no way to see it again.
export function TokenCreatedPanel({
  token,
  secret,
  kind = "created",
  previousUntil,
  onDone,
  source = selfTokenSource,
}: TokenCreatedPanelProps) {
  const t = useT();
  const body = useRef<HTMLDivElement>(null);
  const rotated = kind === "rotated";
  const copy = rotated ? "tokens.created.rotated" : "tokens.created";
  const oldSecretUntil = previousUntil ? formatClock(previousUntil) : undefined;

  // Focus goes to the Copy button, the first control in the block.
  useEffect(() => {
    body.current?.querySelector("button")?.focus();
  }, []);

  // min-w-0: DialogContent is a grid, and without it the 53-character token
  // sets the column's minimum, widening the dialog past a 320px screen (UC-16).
  // The token scrolls inside its own block instead.
  return (
    <div className="flex min-w-0 flex-col gap-4">
      <Alert variant="warning">
        <TriangleAlert aria-hidden="true" />
        <AlertTitle>{t(`${copy}.warningTitle`)}</AlertTitle>
        <AlertDescription>{t(`${copy}.warningBody`)}</AlertDescription>
      </Alert>
      <div ref={body}>
        <CopyableCode code={secret} label={t(`${copy}.copyLabel`)} />
      </div>
      <p className="text-sm text-muted-foreground">{t("tokens.created.usage")}</p>
      <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1 text-sm">
        {(source.summaryRows ?? []).map((row) => (
          <Fragment key={row.label}>
            <dt className="text-xs font-semibold text-muted-foreground">{row.label}</dt>
            <dd className="min-w-0 break-words">{row.value}</dd>
          </Fragment>
        ))}
        <dt className="text-xs font-semibold text-muted-foreground">{t("tokens.created.name")}</dt>
        <dd className="min-w-0 break-words">{token.name}</dd>
        <dt className="text-xs font-semibold text-muted-foreground">
          {t("tokens.created.expires")}
        </dt>
        <dd>
          {token.expiresAt ? new Date(token.expiresAt).toLocaleDateString() : t("tokens.never")}
        </dd>
        <dt className="text-xs font-semibold text-muted-foreground">
          {t("tokens.created.access")}
        </dt>
        <dd>{t(token.mode === "write" ? "tokens.mode.write" : "tokens.mode.read")}</dd>
        <dt className="text-xs font-semibold text-muted-foreground">
          {t("tokens.created.environments")}
        </dt>
        <dd className="min-w-0 break-words">{environmentsText(token, t)}</dd>
        {rotated ? (
          <>
            <dt className="text-xs font-semibold text-muted-foreground">
              {t("tokens.created.oldSecret.label")}
            </dt>
            <dd>
              {oldSecretUntil
                ? t("tokens.created.oldSecret.until", { time: oldSecretUntil })
                : t("tokens.created.oldSecret.stopped")}
            </dd>
          </>
        ) : null}
      </dl>
      <DialogFooter>
        <Button type="button" className="h-11 md:h-8" onClick={onDone}>
          {t("tokens.created.done")}
        </Button>
      </DialogFooter>
    </div>
  );
}
