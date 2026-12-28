// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { type QueryKey, useQueryClient } from "@tanstack/react-query";
import { useRouter } from "@tanstack/react-router";
import { type RefObject, useEffect } from "react";

// A person who arrives at a section's anchor in the address, from the bell, the screen that waited
// for an update or a link, is put on that section: it comes into view and its heading takes the
// focus. The router tells of every navigation that ended, one to the same address again included.
// What the section shows is read again then, since the bell can know more than a page that was open
// already does. queryKey must keep its identity between renders. Outside a router there is no
// address to arrive by.
export function useArrival(
  anchor: string,
  queryKey: QueryKey,
  section: RefObject<HTMLElement | null>,
  heading: RefObject<HTMLHeadingElement | null>,
) {
  const router = useRouter({ warn: false });
  const client = useQueryClient();
  useEffect(() => {
    if (!router) return;
    const arrive = () => {
      if (router.state.location.hash !== anchor) return;
      section.current?.scrollIntoView({ block: "start" });
      heading.current?.focus({ preventScroll: true });
      // A read that is out already, as on a first load, is not sent twice.
      void client.invalidateQueries({ queryKey, exact: true }, { cancelRefetch: false });
    };
    arrive();
    return router.subscribe("onResolved", arrive);
  }, [router, client, anchor, queryKey, section, heading]);
}
