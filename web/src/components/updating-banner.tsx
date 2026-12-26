// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery, useQueryClient } from "@tanstack/react-query";
import { CircleArrowUp } from "lucide-react";
import { useEffect, useLayoutEffect, useRef, useState, useSyncExternalStore } from "react";

import { api } from "@/api/client";
import { Button } from "@/components/ui/button";
import { fetchVersion } from "@/components/version-footer";
import { useT } from "@/i18n/use-t";
import { toastUpdating } from "@/lib/toast";
import { onChangeRefused, usePauseState } from "@/lib/updating";

declare const __TIERPLAN_SOURCE_URL__: string;

const GUIDE = `${__TIERPLAN_SOURCE_URL__}/blob/main/docs/upgrade.md#if-a-one-click-update-does-not-finish`;

export const ASK_EVERY_MS = 5000;
// One question for the version gives up after this, so that a connection the restart left hanging
// does not hold the next one.
const ASK_LIMIT_MS = 3000;
export const SILENT_AFTER_MS = 5 * 60_000;

// The screen that waits for an update says more than the banner, so it keeps the banner hidden.
let hiders = 0;
const watchers = new Set<() => void>();

function watch(watcher: () => void): () => void {
  watchers.add(watcher);
  return () => {
    watchers.delete(watcher);
  };
}

function hide(by: number): void {
  hiders += by;
  for (const watcher of watchers) watcher();
}

// hideUpdatingBanner keeps the banner from being drawn until the returned function is called;
// calling that twice does nothing the second time.
export function hideUpdatingBanner(): () => void {
  hide(1);
  let released = false;
  return () => {
    if (released) return;
    released = true;
    hide(-1);
  };
}

// useAskForVersion asks every few seconds while on. The client reports each answer, which is how
// the end of the pause is learned by a page that nobody touches.
function useAskForVersion(on: boolean): void {
  useEffect(() => {
    if (!on) return;
    let stopped = false;
    let next: ReturnType<typeof setTimeout>;
    async function ask() {
      const abort = new AbortController();
      const limit = setTimeout(() => abort.abort(), ASK_LIMIT_MS);
      try {
        await api.GET("/api/version", { signal: abort.signal });
      } catch {
        // No answer: the next question follows.
      } finally {
        clearTimeout(limit);
      }
      if (!stopped) next = setTimeout(ask, ASK_EVERY_MS);
    }
    next = setTimeout(ask, ASK_EVERY_MS);
    return () => {
      stopped = true;
      clearTimeout(next);
    };
  }, [on]);
}

// useSilent says that no answer has come for a long while, counted from the latest one.
function useSilent(paused: boolean, answers: number): boolean {
  const [silent, setSilent] = useState(false);
  // biome-ignore lint/correctness/useExhaustiveDependencies: each answer starts the wait again.
  useEffect(() => {
    setSilent(false);
    if (!paused) return;
    const wait = setTimeout(() => setSilent(true), SILENT_AFTER_MS);
    return () => clearTimeout(wait);
  }, [paused, answers]);
  return silent;
}

// The sidebar is fixed to the top of the window, where the banner stays too, so it is told how much
// of the top the banner takes (components/ui/sidebar.tsx reads --top-banner).
function useTopBanner(shown: boolean) {
  const banner = useRef<HTMLDivElement>(null);
  useLayoutEffect(() => {
    const element = banner.current;
    if (!shown || !element) return;
    const root = document.documentElement.style;
    const tell = () => root.setProperty("--top-banner", `${element.offsetHeight}px`);
    tell();
    const observer = new ResizeObserver(tell);
    observer.observe(element);
    return () => {
      observer.disconnect();
      root.removeProperty("--top-banner");
    };
  }, [shown]);
  return banner;
}

// UpdatingBanner is the one place that says TierPlan is being updated (UI-SPEC screen 4). It is
// mounted once, in the root layout. Its status region is always there, so that what appears in it is
// announced; it takes no focus and cannot be dismissed. It never reloads the page: the page may
// hold an unsaved draft.
export function UpdatingBanner() {
  const t = useT();
  const queryClient = useQueryClient();
  const { paused, answers, loaded, current } = usePauseState();
  const hidden = useSyncExternalStore(watch, () => hiders > 0);
  const silent = useSilent(paused, answers);

  // Read once as the page loads, so that it is known which version this page came from.
  useQuery({ queryKey: ["version"], queryFn: fetchVersion, staleTime: Number.POSITIVE_INFINITY });
  useAskForVersion(paused && !hidden);
  useEffect(() => onChangeRefused(() => toastUpdating()), []);

  // What was read while changes were held may have changed since.
  const wasPaused = useRef(paused);
  useEffect(() => {
    if (wasPaused.current && !paused) void queryClient.invalidateQueries();
    wasPaused.current = paused;
  }, [paused, queryClient]);

  const over = !paused && answers > 0;
  const otherVersion = over && loaded && current && loaded.display !== current.display;
  const shown = !hidden && (paused || Boolean(otherVersion));
  const banner = useTopBanner(shown);

  return (
    <div
      ref={banner}
      role="status"
      data-testid="updating-banner"
      className={
        shown
          ? "sticky top-0 z-40 border-b border-status-warning bg-background text-sm text-status-warning-text"
          : undefined
      }
    >
      {shown ? (
        // The tint lies over an opaque ground, so that the page does not show through as it scrolls.
        <div className="flex flex-wrap items-center gap-2 bg-status-warning/15 px-4 py-2 md:px-6">
          {/* The icon stays beside its sentence when what follows wraps onto its own line. */}
          <div className="flex min-w-0 items-center gap-2">
            <CircleArrowUp aria-hidden="true" className="size-4 shrink-0" />
            <p className="min-w-0 break-words">
              {paused
                ? t("common.updating.paused")
                : t("common.updating.newVersion", { version: current?.version })}
            </p>
          </div>
          {paused ? (
            <>
              {silent ? (
                <>
                  <p className="min-w-0 break-words">{t("common.updating.silent")}</p>
                  <a
                    href={GUIDE}
                    target="_blank"
                    rel="noopener noreferrer"
                    className="rounded-sm underline underline-offset-2 focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
                  >
                    {t("common.updating.guide")}
                  </a>
                </>
              ) : null}
            </>
          ) : (
            <Button
              type="button"
              variant="outline"
              size="sm"
              className="max-md:h-11"
              onClick={() => window.location.reload()}
            >
              {t("common.updating.reload")}
            </Button>
          )}
        </div>
      ) : null}
      {over && !otherVersion && !hidden ? (
        <span className="sr-only">{t("common.updating.over")}</span>
      ) : null}
    </div>
  );
}
