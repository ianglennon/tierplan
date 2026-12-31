// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery } from "@tanstack/react-query";
import type { RefObject } from "react";

import { type SelfUpdateInfo, selfUpdateQuery } from "@/api/selfupdate";
import { Button } from "@/components/ui/button";
import { UpdateProgressLink } from "@/features/settings/about-shared";
import { buttonWord, restRuns, showsUpdateButton } from "@/features/settings/readiness-status";
import { useLeaving } from "@/features/settings/use-focus-keeper";
import { usePermission } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";

// The button that updates TierPlan, in the action row of TierPlan updates, and the line that stands
// under the row while an update runs, on the server or after it on the proxies and agents (SELF-03,
// SELF-09; D-01, D-04, D-09; Phase 54 D-45). It is never drawn disabled:
// a disabled button cannot say why. Failed readiness checks do not take it away, since the dialog
// shows them and offers no Update now.

const KEY = "settings.about.update.button";

export interface ButtonOffer {
  version: string;
  skipped: boolean;
}

export type UpdateButtonView =
  | { kind: "none" }
  | { kind: "button"; version: string }
  | { kind: "inProgress"; version: string }
  | { kind: "restRunning" };

// What is drawn, from the state of updates, the release on offer and whether this person may update
// TierPlan. state is undefined while it is not read and after a read that failed. The first
// condition that does not hold decides.
export function updateButtonView({
  state,
  offer,
  mayUpdate,
}: {
  state: SelfUpdateInfo | undefined;
  offer: ButtonOffer | null;
  mayUpdate: boolean;
}): UpdateButtonView {
  if (!mayUpdate || !state || !offer || offer.skipped) return { kind: "none" };
  if (state.inProgress) return { kind: "inProgress", version: state.inProgress.to };
  if (restRuns(state.progress)) return { kind: "restRunning" };
  if (showsUpdateButton(buttonWord(state.button, mayUpdate), offer.skipped)) {
    return { kind: "button", version: offer.version };
  }
  return { kind: "none" };
}

export function useUpdateButtonView(offer: ButtonOffer | null): UpdateButtonView {
  const state = useQuery(selfUpdateQuery);
  const mayUpdate = usePermission("self_update.manage");
  return updateButtonView({ state: state.isError ? undefined : state.data, offer, mayUpdate });
}

// Pressing it opens the dialog and starts nothing. A button that leaves the page with the focus on
// it says so through onLeave.
export function UpdateButton({
  version,
  onOpen,
  onLeave,
  buttonRef,
}: {
  version: string;
  onOpen: (version: string) => void;
  onLeave: () => void;
  buttonRef: RefObject<HTMLButtonElement | null>;
}) {
  const t = useT();
  useLeaving(buttonRef, onLeave);
  return (
    <Button
      ref={buttonRef}
      type="button"
      className="h-auto min-h-11 max-w-full shrink whitespace-normal py-1 wrap-anywhere md:min-h-8"
      onClick={() => onOpen(version)}
    >
      {t(`${KEY}.label`, { version })}
    </Button>
  );
}

// The one muted line under the action row.
export function UpdateLine({ view }: { view: UpdateButtonView }) {
  const t = useT();
  if (view.kind === "restRunning") {
    return (
      <p className="text-muted-foreground wrap-anywhere">
        {t(`${KEY}.restRunning`)} <UpdateProgressLink label={t(`${KEY}.viewProgress`)} />
      </p>
    );
  }
  if (view.kind !== "inProgress") return null;
  return (
    <p className="text-muted-foreground wrap-anywhere">
      {t(`${KEY}.inProgress`, { version: view.version })}
    </p>
  );
}
