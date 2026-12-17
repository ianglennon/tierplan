// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useRef, useState } from "react";

import { enableServiceAccount, type ServiceAccountDetail } from "@/api/service-accounts";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { Spinner } from "@/components/ui/spinner";
import { DeleteServiceAccountDialog } from "@/features/access/delete-service-account-dialog";
import { DisableServiceAccountDialog } from "@/features/access/disable-service-account-dialog";
import { SettingsCard } from "@/features/environments/settings-card";
import { useT } from "@/i18n/use-t";
import { toastSuccess } from "@/lib/toast";

// 44px targets under 768px (D-64), the dense 32px size from there up.
const TOUCH_HEIGHT = "h-11 md:h-8";

interface ServiceAccountAccountCardProps {
  account: ServiceAccountDetail;
  // Called with the account as the server now has it, or with nothing when the screen should
  // simply read it again.
  onChanged: (account?: ServiceAccountDetail) => void;
  // Called once the account is deleted, when there is no page left to show.
  onDeleted: () => void;
}

// ServiceAccountAccountCard is the last card of the page: the actions that change whether the
// account works at all (D-13, UI-SPEC G). An active account offers Disable service account and
// Delete service account…, a disabled one Enable service account and Delete service account…,
// never all three. There is no last-admin guard, because a service account is never an admin
// (D-08). Enable runs at once; Disable and Delete ask first.
export function ServiceAccountAccountCard({
  account,
  onChanged,
  onDeleted,
}: ServiceAccountAccountCardProps) {
  const t = useT();
  const [disabling, setDisabling] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const [enabling, setEnabling] = useState(false);
  const [error, setError] = useState<string | null>(null);
  // A second click can land before the pending state has rendered.
  const inFlight = useRef(false);
  const isDisabled = account.status === "disabled";

  async function enable() {
    if (inFlight.current) return;
    inFlight.current = true;
    setEnabling(true);
    setError(null);
    try {
      const result = await enableServiceAccount(account.id);
      if (result.kind === "ok") {
        toastSuccess(t("serviceAccounts.account.toast.enabled", { name: account.name }));
        onChanged(result.account);
        return;
      }
      setError(
        result.kind === "gone"
          ? t("serviceAccounts.tokens.accountGone", { name: account.name })
          : t("serviceAccounts.account.errors.enableFailed", { name: account.name }),
      );
      onChanged();
    } finally {
      inFlight.current = false;
      setEnabling(false);
    }
  }

  return (
    <SettingsCard title={t("serviceAccounts.page.cards.account")} id="account">
      {error ? (
        <Alert variant="destructive" role="alert">
          <AlertDescription className="break-words">{error}</AlertDescription>
        </Alert>
      ) : null}
      <div className="flex flex-wrap items-center gap-3">
        {isDisabled ? (
          <Button
            type="button"
            variant="outline"
            className={`${TOUCH_HEIGHT} max-md:w-full`}
            disabled={enabling}
            onClick={() => void enable()}
          >
            {enabling ? (
              <>
                <Spinner aria-hidden="true" />
                {t("serviceAccounts.account.enabling")}
              </>
            ) : (
              t("serviceAccounts.account.enable")
            )}
          </Button>
        ) : (
          <Button
            type="button"
            variant="outline"
            className={`${TOUCH_HEIGHT} max-md:w-full`}
            onClick={() => setDisabling(true)}
          >
            {t("serviceAccounts.account.disable")}
          </Button>
        )}
        <Button
          type="button"
          variant="outline"
          className={`${TOUCH_HEIGHT} border-destructive/40 text-destructive hover:text-destructive max-md:w-full`}
          onClick={() => setDeleting(true)}
        >
          {t("serviceAccounts.account.delete")}
        </Button>
      </div>
      <DisableServiceAccountDialog
        account={disabling ? account : null}
        onClose={() => setDisabling(false)}
        onDone={() => {
          setDisabling(false);
          onChanged();
        }}
      />
      <DeleteServiceAccountDialog
        account={deleting ? account : null}
        onClose={() => setDeleting(false)}
        onDone={() => {
          setDeleting(false);
          onDeleted();
        }}
      />
    </SettingsCard>
  );
}
