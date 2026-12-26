// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useRef } from "react";

import { type ReleaseState, releasesQuery } from "@/api/releases";
import { SELF_UPDATE_KEY } from "@/api/selfupdate";

// What of the release state the server's answer about its own update hangs on: whether the check is
// on, the version offered, skipped and held back, and whether a check has run, has succeeded and has
// failed the last time. The last three are part of why there is no command. The times themselves and
// which error it was are not in it, so that an ordinary check reads nothing.
const offerOf = (state: ReleaseState) =>
  JSON.stringify([
    state.enabled,
    state.offer?.version ?? "",
    state.skip?.version ?? "",
    state.blocked?.version ?? "",
    state.lastCheckAt === undefined,
    state.lastOkAt === undefined,
    state.lastErrorCode !== "",
  ]);

// Reads the server's answer about its own update again when a check, a skip, an undo or the saved
// switch changes, on this page, the release on offer or why there is none, so that what the sections
// below say never contradicts the one above them (D-49). It is no polling: it asks for nothing and
// only watches what the page has been told of the releases.
export function useSelfUpdateRefresh(): void {
  const client = useQueryClient();
  const { data: offer } = useQuery({
    queryKey: releasesQuery.queryKey,
    queryFn: releasesQuery.queryFn,
    // The section above reads the state. This observer only sees what that leaves behind.
    enabled: false,
    select: offerOf,
  });
  const seen = useRef<string>(undefined);
  useEffect(() => {
    if (offer === undefined) return;
    const before = seen.current;
    seen.current = offer;
    // The first answer the page sees is not a change.
    if (before === undefined || before === offer) return;
    // A first read that is still out was asked before the change, and reading the key again would
    // only wait for it: it is cancelled, so that a new one is sent.
    void client
      .cancelQueries({
        queryKey: SELF_UPDATE_KEY,
        predicate: (query) => query.state.data === undefined,
      })
      .then(() => client.invalidateQueries({ queryKey: SELF_UPDATE_KEY }));
  }, [offer, client]);
}
