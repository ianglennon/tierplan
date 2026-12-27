// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { type RefObject, useEffect, useRef } from "react";
import { createPortal } from "react-dom";

import { Card, CardContent, CardHeader } from "@/components/ui/card";
import { Spinner } from "@/components/ui/spinner";
import { useT } from "@/i18n/use-t";

// useBlockUnload asks the browser to confirm before the page is closed or
// reloaded while active. A restore is the one request in the app that blocks
// navigation (UI-SPEC "Backup page").
export function useBlockUnload(active: boolean): void {
  useEffect(() => {
    if (!active) return;
    const hold = (event: BeforeUnloadEvent) => {
      event.preventDefault();
      // Older browsers need a value set for the prompt to show.
      event.returnValue = "";
    };
    window.addEventListener("beforeunload", hold);
    return () => window.removeEventListener("beforeunload", hold);
  }, [active]);
}

// useModalCover makes a full-window cover modal in fact, since it only looks it. Everything else on
// the page is made inert, so the keyboard cannot reach the sidebar behind it, and focus moves onto
// the card so a screen reader lands on it. The waiting screen of an update uses it too.
export function useModalCover(
  host: RefObject<HTMLElement | null>,
  card: RefObject<HTMLElement | null>,
): void {
  useEffect(() => {
    const behind: Element[] = [];
    const hide = (el: Node) => {
      if (!(el instanceof Element) || el === host.current || el.hasAttribute("inert")) return;
      el.setAttribute("inert", "");
      behind.push(el);
    };
    for (const el of Array.from(document.body.children)) hide(el);
    // And what is added later, such as a palette opened by its keys.
    const added = new MutationObserver((records) => {
      for (const record of records) record.addedNodes.forEach(hide);
    });
    added.observe(document.body, { childList: true });
    card.current?.focus();
    return () => {
      added.disconnect();
      for (const el of behind) el.removeAttribute("inert");
    };
  }, [host, card]);
}

// RestoringOverlay covers the page while TierPlan restarts into the backup. It is
// a status, not an alert: nothing has gone wrong. It holds the beforeunload
// prompt for as long as it is mounted.
export function RestoringOverlay() {
  const t = useT();
  useBlockUnload(true);
  const host = useRef<HTMLDivElement>(null);
  const card = useRef<HTMLDivElement>(null);
  useModalCover(host, card);
  return createPortal(
    <div
      ref={host}
      className="fixed inset-0 z-[60] flex items-center justify-center bg-background/80 p-4 backdrop-blur-sm"
    >
      <Card ref={card} tabIndex={-1} role="status" className="w-full max-w-sm outline-none">
        <CardHeader>
          <h3 className="flex items-center gap-2 text-base font-semibold">
            <Spinner aria-hidden="true" />
            {t("restore.overlay.title")}
          </h3>
        </CardHeader>
        <CardContent>
          <p className="text-sm text-muted-foreground">{t("restore.overlay.body")}</p>
        </CardContent>
      </Card>
    </div>,
    document.body,
  );
}
