// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQueryClient } from "@tanstack/react-query";
import { useRouter } from "@tanstack/react-router";
import { type LucideIcon, TriangleAlert, Undo2 } from "lucide-react";
import { useCallback, useEffect, useId, useRef, useState } from "react";
import { createPortal } from "react-dom";

import { setCsrfToken, suspendSessionReactions } from "@/api/client";
import {
  tellUpdateNotStarted,
  useWatchedUpdate,
  type WatchedUpdate,
  watchUpdate,
} from "@/api/selfupdate";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardHeader } from "@/components/ui/card";
import { Spinner } from "@/components/ui/spinner";
import { hideUpdatingBanner } from "@/components/updating-banner";
import { useBlockUnload, useModalCover } from "@/features/backup/restoring-overlay";
import { UNFINISHED_GUIDE } from "@/features/settings/about-shared";
import {
  nextWatch,
  PROBE_EVERY_MS,
  probe,
  startWatch,
  type Watch,
} from "@/features/settings/update-watch";
import { dataKey, outcomeKind, reasonKey } from "@/features/settings/update-words";
import { useT } from "@/i18n/use-t";
import { withBase } from "@/lib/base-path";
import { usePauseState } from "@/lib/updating";

// The screen that waits for an update (SELF-08, SELF-09; D-43, D-45; the UI spec's screen 3). It is
// drawn over every page of the signed-in layout while an update is watched, so that nothing else can
// be reached and no page reacts to a server that is held, silent or changed. update-watch decides
// what may be said; this draws it, and lets go of the page on every way out.

const KEY = "settings.about.update.waiting";

const LAST_UPDATE = "/settings/about#last-update";
// Where a page goes instead when the update goes on with proxies and agents (Phase 54, D-32).
const PROGRESS = "/settings/about/update-progress#update-progress";

// The late words of the installs where more than a removed container can end the way back (D-07,
// D-24). Every other shape, and one that is not known, has late.body.
const OWN_LATE_BODY: ReadonlySet<string> = new Set(["compose", "swarm_stack", "swarm_service"]);

const lateBody = (shape: string | undefined) =>
  shape && OWN_LATE_BODY.has(shape) ? `${KEY}.late.byShape.${shape}` : `${KEY}.late.body`;

// focusUpdatingCard puts the focus on the waiting screen, if it is drawn, and says whether it did.
// The dialog that closes as the screen appears gives the focus to it. Something in the screen that
// has the focus by then, such as the button of an end that came at once, keeps it.
export function focusUpdatingCard(): boolean {
  const card = document.querySelector<HTMLElement>("[data-updating-card]");
  if (card && !card.contains(document.activeElement)) card.focus();
  return card !== null;
}

// A number of its own for each watch, so that a second update draws the screen anew.
const numbers = new WeakMap<WatchedUpdate, number>();
let count = 0;

function numberOf(watched: WatchedUpdate): number {
  let number = numbers.get(watched);
  if (number === undefined) {
    number = ++count;
    numbers.set(watched, number);
  }
  return number;
}

export function UpdatingOverlay() {
  const watched = useWatchedUpdate();
  return watched ? <Waiting key={numberOf(watched)} watched={watched} /> : null;
}

// Asks at once and then a while after each answer, until the watch has ended.
function useProbes(first: Watch): Watch {
  const [watch, setWatch] = useState(first);
  useEffect(() => {
    let current = first;
    let stopped = false;
    let timer: number | undefined;
    const ask = async () => {
      const seen = await probe();
      if (stopped) return;
      current = nextWatch(current, seen, Date.now());
      setWatch(current);
      if (!current.end) timer = window.setTimeout(ask, PROBE_EVERY_MS);
    };
    void ask();
    return () => {
      stopped = true;
      window.clearTimeout(timer);
    };
  }, [first]);
  return watch;
}

// A new document, on one of two places of this page's own: the answer only chooses between them.
// Nothing of the watch outlives it, so it happens once.
function reloadOn(place: typeof LAST_UPDATE | typeof PROGRESS) {
  window.history.replaceState(window.history.state, "", withBase(place));
  window.location.reload();
}

interface Words {
  title: string;
  lines: string[];
  icon?: LucideIcon;
  guide?: boolean;
  button?: "see" | "signIn";
}

function useWords(watch: Watch): Words {
  const t = useT();
  const { end } = watch;
  if (end?.kind === "outcome") {
    const { last } = end;
    const reason = t(reasonKey(last.reason, last.service));
    const kind = outcomeKind(last);
    const data = dataKey(last);
    const said = data ? [t(data)] : [];
    if (kind === "rolledBack") {
      return {
        title: t(`${KEY}.rolledBack`, { from: last.from }),
        lines: [t(`${KEY}.didntWork`, { to: last.to, reason }), ...said],
        icon: Undo2,
        button: "see",
      };
    }
    return {
      title: t(`${KEY}.${kind === "unchanged" ? "unchanged" : "failed"}`, { to: last.to }),
      lines: [reason, ...said],
      icon: TriangleAlert,
      guide: kind !== "unchanged",
      button: "see",
    };
  }
  if (end?.kind === "noRecord") {
    return {
      title: t(`${KEY}.noRecord.title`),
      lines: [t(`${KEY}.noRecord.body`, { version: end.version })],
      button: "see",
    };
  }
  if (end?.kind === "signedOut" && !end.changed) {
    return { title: t(`${KEY}.signedOut`), lines: [], button: "signIn" };
  }
  if (!end && watch.late) {
    return {
      title: t(`${KEY}.late.${watch.answering ? "answering" : "silent"}`),
      lines: [t(lateBody(watch.shape))],
      guide: true,
    };
  }
  // Waiting. The ends that leave at once draw it for the moment before they do.
  return {
    title: t(`${KEY}.title`, { version: watch.version }),
    lines: [t(`${KEY}.stage.${watch.stage}`, { version: watch.running })],
  };
}

function Waiting({ watched }: { watched: WatchedUpdate }) {
  const t = useT();
  const router = useRouter();
  const client = useQueryClient();
  const loaded = usePauseState().loaded?.display;
  const [first] = useState(() => startWatch(watched, loaded, Date.now()));
  const watch = useProbes(first);
  const { end, late } = watch;

  // No 401, 403, 404 or 503 moves the page, and the banner is not drawn, until the screen goes.
  useEffect(() => {
    const showBanner = hideUpdatingBanner();
    const resume = suspendSessionReactions();
    return () => {
      showBanner();
      resume();
    };
  }, []);
  // Leaving the page while the update runs is asked about once more.
  useBlockUnload(!end && !late);

  const host = useRef<HTMLDivElement>(null);
  const card = useRef<HTMLDivElement>(null);
  useModalCover(host, card);
  // After the cover: what was behind can take the focus again by now.
  useEffect(
    () => () => {
      if (document.activeElement === document.body) {
        document.getElementById("main")?.focus({ preventScroll: true });
      }
    },
    [],
  );

  // The ends that need nothing from the person leave at once.
  const gone = useRef(false);
  useEffect(() => {
    if (!end || gone.current) return;
    if (end.kind === "notStarted") {
      gone.current = true;
      // The dialog comes back on About and says so.
      tellUpdateNotStarted(watch.version);
      watchUpdate(null);
      void router.navigate({ to: "/settings/about" });
      return;
    }
    const reload =
      end.kind === "updated" ||
      end.kind === "forbidden" ||
      (end.kind === "signedOut" && end.changed);
    if (!reload) return;
    gone.current = true;
    watchUpdate(null);
    reloadOn(end.kind === "updated" && end.follow ? PROGRESS : LAST_UPDATE);
  }, [end, watch.version, router]);

  const words = useWords(watch);
  // The one button of an end that stays takes the focus. Being late is no end and moves nothing.
  const takeFocus = useCallback((button: HTMLButtonElement | null) => button?.focus(), []);

  const seeWhatHappened = () => {
    watchUpdate(null);
    if (end && "changed" in end && end.changed) {
      reloadOn(LAST_UPDATE);
      return;
    }
    void router.navigate({ to: "/settings/about", hash: "last-update" });
    void client.invalidateQueries();
  };
  // The screen goes only once sign-in is there: released before, the 401 that sign-in itself gets
  // would send the browser there again, and without the way back to Last update.
  const signIn = () => {
    setCsrfToken(null);
    void router
      .navigate({ to: "/login", search: { next: LAST_UPDATE, expired: true }, replace: true })
      .then(() => {
        watchUpdate(null);
        client.clear();
      });
  };

  // Each new sentence is told once. The region is there before its text, so that it is read.
  let tell = words.lines[0] ?? words.title;
  if (end?.kind === "outcome" || end?.kind === "noRecord") {
    tell = [words.title, ...words.lines].join(" ");
  }
  const [said, setSaid] = useState("");
  useEffect(() => setSaid(tell), [tell]);

  const titleId = useId();
  const linesId = useId();
  const Icon = words.icon;
  const note = "text-sm text-muted-foreground";
  return createPortal(
    <div
      ref={host}
      className="fixed inset-0 z-[60] overflow-y-auto bg-background/80 backdrop-blur-sm"
    >
      <div className="flex min-h-full items-center justify-center p-4">
        <Card
          ref={card}
          tabIndex={-1}
          role="dialog"
          aria-modal="true"
          aria-labelledby={titleId}
          aria-describedby={words.lines.length > 0 ? linesId : undefined}
          data-updating-card=""
          className="w-full max-w-sm outline-none"
        >
          <CardHeader>
            <h2 id={titleId} className="flex items-start gap-2 text-base font-semibold">
              {!end && !late ? <Spinner aria-hidden="true" className="mt-1 shrink-0" /> : null}
              {Icon ? <Icon aria-hidden="true" className="mt-1 size-4 shrink-0" /> : null}
              <span className="min-w-0 wrap-anywhere">{words.title}</span>
            </h2>
          </CardHeader>
          <CardContent className="flex flex-col gap-3">
            {words.lines.length > 0 ? (
              <div id={linesId} data-slot="updating-lines" className="flex flex-col gap-2 text-sm">
                {words.lines.map((line) => (
                  <p key={line} className="wrap-anywhere">
                    {line}
                  </p>
                ))}
              </div>
            ) : null}
            {end ? null : (
              <div className="flex flex-col gap-2">
                <p data-slot="updating-note" className={note}>
                  {t(`${KEY}.note`)}
                </p>
                {watch.slow && !late ? (
                  <p data-slot="updating-note" className={note}>
                    {t(`${KEY}.slow`)}
                  </p>
                ) : null}
              </div>
            )}
            {words.guide ? (
              <a
                href={UNFINISHED_GUIDE}
                target="_blank"
                rel="noopener noreferrer"
                className="self-start rounded-sm text-sm underline underline-offset-4 focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
              >
                {t("common.updating.guide")}
              </a>
            ) : null}
            {words.button ? (
              <Button
                ref={takeFocus}
                type="button"
                className="h-auto min-h-11 max-w-full shrink self-end py-1 whitespace-normal md:min-h-8"
                onClick={words.button === "see" ? seeWhatHappened : signIn}
              >
                {t(`${KEY}.${words.button === "see" ? "see" : "signIn"}`)}
              </Button>
            ) : null}
          </CardContent>
          <div role="status" aria-live="polite" className="sr-only">
            {said}
          </div>
        </Card>
      </div>
    </div>,
    document.body,
  );
}
