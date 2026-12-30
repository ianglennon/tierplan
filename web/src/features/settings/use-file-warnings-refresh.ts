// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useRef } from "react";

import { type InstallInfo, installQuery } from "@/api/selfupdate";
import { WARNINGS_KEY } from "@/api/warnings";

// What the answer about the install says of the person's compose or stack file; empty when it says
// nothing of one.
const fileStateOf = (info: InstallInfo) => info.fileImage?.state ?? "";

// Reads the warnings again when a read of the install says something else of the file, so that the
// bell and the section of About agree: a read of the install is what renews the server's fact. It
// asks for no install itself.
export function useFileWarningsRefresh(): void {
  const client = useQueryClient();
  const { data: state } = useQuery({
    // With the query's own gcTime, which keeps no answer once the page is left.
    ...installQuery,
    // The sections ask for the install. This observer only sees what that leaves behind.
    enabled: false,
    select: fileStateOf,
  });
  const seen = useRef<string>(undefined);
  useEffect(() => {
    if (state === undefined) return;
    const before = seen.current;
    seen.current = state;
    // The first answer the page sees is not a change.
    if (before === undefined || before === state) return;
    // A first read that is still out was asked before the change, and reading the key again would
    // only wait for it: it is cancelled, so that a new one is sent.
    void client
      .cancelQueries({
        queryKey: WARNINGS_KEY,
        predicate: (query) => query.state.data === undefined,
      })
      .then(() => client.invalidateQueries({ queryKey: WARNINGS_KEY }));
  }, [state, client]);
}
