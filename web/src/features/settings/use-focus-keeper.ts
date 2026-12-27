// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { type FocusEvent, type RefObject, useLayoutEffect, useRef } from "react";

// Keeps the focus from falling to the page when a new answer takes away the element of a section of
// About that has it: a copy button, a code block, a link or Try again. The heading gets it then. The
// section hands the two handlers its focus events.
export function useFocusKeeper(heading: RefObject<HTMLHeadingElement | null>) {
  // The element of the section that has the focus, while it has it.
  const held = useRef<Element | null>(null);
  useLayoutEffect(() => {
    const node = held.current;
    if (!node || node.isConnected) return;
    held.current = null;
    // Not from a person who has put the focus somewhere else in the meantime.
    const at = document.activeElement;
    if (at === null || at === document.body) heading.current?.focus();
  });
  return {
    onFocus: (event: FocusEvent) => {
      held.current = event.target;
    },
    // A window that loses the focus leaves the element the active one, and it is kept. React sends
    // no blur for an element that it removes itself.
    onBlur: (event: FocusEvent) => {
      if (document.activeElement !== event.target) held.current = null;
    },
  };
}

// Tells of a button that leaves the page while it has the focus, so that its section can hand the
// focus on. It runs while the button is still in the document.
export function useLeaving(buttonRef: RefObject<HTMLElement | null>, leaving: () => void) {
  const told = useRef(leaving);
  told.current = leaving;
  useLayoutEffect(() => {
    const button = buttonRef.current;
    return () => {
      if (button !== null && document.activeElement === button) told.current();
    };
  }, [buttonRef]);
}
