// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useRouter } from "@tanstack/react-router";

import { api, getUnauthorizedHandler, setCsrfToken, setUnauthorizedHandler } from "@/api/client";
import { queryClient } from "@/api/query-client";
import { tellUpdateNotStarted, watchUpdate } from "@/api/selfupdate";
import { useT } from "@/i18n/use-t";
import { toastError, toastUpdating } from "@/lib/toast";
import { isPaused } from "@/lib/updating";

// useSignOut is the one way the app ends a session, used by the user menu and
// by the signed-in bar on the pages outside the shell.
//
// The rule (WR-17): the user must never believe they are signed out while the
// server session lives. The browser leaves the signed-in state only when the
// server confirms, with a 2xx or with a 401 (the session was already gone). A
// 403, 429, 5xx or a network failure is reported with a toast and changes
// nothing: the CSRF token and the cache stay, the expired-session handler is
// armed again and the user stays where they were. While TierPlan is updated it
// refuses this like every change, and the toast says that the person is still
// signed in.
export function useSignOut(): () => Promise<void> {
  const t = useT();
  const router = useRouter();

  return async function signOut() {
    // A deliberate sign-out is not an expired session, so a 401 on the way must
    // not show the "session expired" notice. Keep the handler to put it back.
    const handler = getUnauthorizedHandler();
    setUnauthorizedHandler(null);

    // A sign-out that did not happen. The general sentence of a paused TierPlan
    // ("nothing was saved") would not say the one thing that matters here.
    function stayed(message: string) {
      setUnauthorizedHandler(handler);
      if (isPaused()) toastUpdating(t("common.updating.signOut"));
      else toastError(message);
    }

    let status: number;
    try {
      const { response } = await api.POST("/api/auth/logout");
      status = response.ok ? 204 : response.status;
    } catch {
      stayed(t("common.errors.unreachable"));
      return;
    }

    if (status === 204 || status === 401) {
      setCsrfToken(null);
      // Nor is the next person shown an update that this one was waiting for.
      watchUpdate(null);
      tellUpdateNotStarted(null);
      await router.navigate({ to: "/login", replace: true });
      // Only now that the signed-in pages are gone: nothing they fetched stays
      // behind for the next person at this browser.
      queryClient.clear();
      return;
    }

    stayed(t("common.mutationFailed"));
  };
}
