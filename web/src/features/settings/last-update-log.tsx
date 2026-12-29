// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery } from "@tanstack/react-query";
import { Check, ChevronDown, ChevronRight, Copy } from "lucide-react";
import { useEffect, useRef, useState } from "react";

import { updateLogQuery } from "@/api/selfupdate";
import { copyText } from "@/components/copyable-code";
import { Button } from "@/components/ui/button";
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import { Skeleton } from "@/components/ui/skeleton";
import { stripAnsi } from "@/features/logs/ansi";
import { LoadFailed } from "@/features/settings/about-shared";
import { useFocusKeeper } from "@/features/settings/use-focus-keeper";
import { usePermission } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";
import { toastError } from "@/lib/toast";

const KEY = "settings.about.lastUpdate.log";
// How long the button says "Copied" before it goes back to "Copy log".
const COPIED_MS = 2000;

// What is left of a line's control characters once its colour codes are gone; a tab stays.
// biome-ignore lint/suspicious/noControlCharactersInRegex: the control characters are the point
const CONTROL = /[\u0000-\u0008\u000a-\u001f\u007f-\u009f]/g;

// The lines as they are drawn and copied: plain text without colour codes. Each line of the
// server's text ends in a newline.
function linesOf(text: string): string[] {
  const lines = text.split("\n");
  if (lines.at(-1) === "") lines.pop();
  return lines.map((line) => stripAnsi(line).replace(CONTROL, ""));
}

// Swarm's error about the task, the lines, and the button that copies all of them. Both texts are of
// a failed version, which nobody checked: they are drawn as text nodes and nothing else (T-52-87,
// T-53-61). The error is not formatted as the lines are. The server keeps at most 200 lines, so all
// of them are drawn.
function Lines({ error, lines, to }: { error: string; lines: string[]; to: string }) {
  const t = useT();
  const block = useRef<HTMLDivElement>(null);
  const region = useRef<HTMLElement>(null);
  const [copied, setCopied] = useState(false);
  const timer = useRef<ReturnType<typeof setTimeout>>(undefined);
  useEffect(() => () => clearTimeout(timer.current), []);

  async function copy() {
    clearTimeout(timer.current);
    const copiedText = (error ? [error, ...lines] : lines).map((line) => `${line}\n`).join("");
    if (await copyText(copiedText, block.current)) {
      setCopied(true);
      timer.current = setTimeout(() => setCopied(false), COPIED_MS);
      return;
    }
    setCopied(false);
    // Left selected, for the person to copy by hand.
    const selection = window.getSelection();
    if (region.current && selection) {
      const range = document.createRange();
      range.selectNodeContents(region.current);
      selection.removeAllRanges();
      selection.addRange(range);
    }
    toastError(t("env.copy.failed"));
  }

  return (
    <div ref={block} className="flex min-w-0 flex-col gap-2">
      <Button
        type="button"
        variant="ghost"
        size="sm"
        className="self-start max-md:h-11"
        onClick={copy}
      >
        {copied ? <Check aria-hidden="true" /> : <Copy aria-hidden="true" />}
        {t(copied ? `${KEY}.copied` : `${KEY}.copy`)}
      </Button>
      <span role="status" className="sr-only">
        {copied ? t(`${KEY}.announce`) : ""}
      </span>
      {/* Focusable, so that a keyboard can scroll it. */}
      <section
        ref={region}
        aria-label={t(`${KEY}.region`, { to })}
        // biome-ignore lint/a11y/noNoninteractiveTabindex: scrollable region
        tabIndex={0}
        className="max-h-96 min-w-0 overflow-y-auto rounded-md border bg-muted p-2 font-mono text-xs leading-relaxed focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
      >
        {error ? (
          <div className="mb-2">
            <p className="font-sans font-semibold">{t(`${KEY}.taskError`)}</p>
            <p className="font-mono text-xs whitespace-pre-wrap wrap-anywhere">{error}</p>
          </div>
        ) : null}
        {lines.map((line, index) => (
          // biome-ignore lint/suspicious/noArrayIndexKey: a line has no identity but its place
          <div key={index} className="min-h-[1lh] whitespace-pre-wrap wrap-anywhere">
            {line}
          </div>
        ))}
        {lines.length === 0 ? (
          <p className="font-sans text-muted-foreground">{t(`${KEY}.none`)}</p>
        ) : null}
      </section>
    </div>
  );
}

// The log of the version that failed (D-41), for instance admins only. Nothing is asked for until a
// person opens it, and it is asked for once. Of a swarm service there may be swarm's error, the log
// or both.
export function LastUpdateLog({
  updateId,
  to,
  hasLog,
}: {
  updateId: string;
  to: string;
  hasLog: boolean;
}) {
  const t = useT();
  const mayRead = usePermission("self_update.manage");
  const heading = useRef<HTMLHeadingElement>(null);
  // The trigger and Try again go away with an answer: the heading takes the focus they had.
  const focusKeeper = useFocusKeeper(heading);
  const [open, setOpen] = useState(false);
  const [asked, setAsked] = useState(false);
  const log = useQuery({ ...updateLogQuery(updateId), enabled: asked && mayRead && hasLog });
  const lines = log.data ? linesOf(log.data.text) : [];
  const error = log.data?.taskError ?? "";
  // None saved, empty, or gone since the page was read.
  const nothing = log.data !== undefined && lines.length === 0 && !error;
  const none = !hasLog || log.data === null || nothing;

  let body = null;
  if (log.data) {
    body = (
      <>
        {log.data.truncated ? (
          <p className="text-muted-foreground">{t(`${KEY}.truncated`)}</p>
        ) : null}
        <Lines error={error} lines={lines} to={to} />
      </>
    );
  } else if (log.isError || log.errorUpdateCount > 0) {
    body = (
      <LoadFailed
        message={t(`${KEY}.loadFailed`)}
        retry={t(`${KEY}.retry`)}
        busy={log.isFetching}
        onRetry={() => void log.refetch()}
        buttonClassName="max-md:min-h-11"
        keepFocus
      />
    );
  } else {
    body = (
      <div aria-busy="true" className="flex max-w-xl flex-col gap-2">
        <span className="sr-only" role="status">
          {t(`${KEY}.loading`)}
        </span>
        <Skeleton className="h-4 w-full" />
        <Skeleton className="h-4 w-5/6" />
        <Skeleton className="h-4 w-2/3" />
      </div>
    );
  }

  let content = null;
  if (!mayRead && hasLog) {
    content = <p className="text-muted-foreground">{t(`${KEY}.adminsOnly`)}</p>;
  } else {
    content = (
      <>
        {mayRead ? <p className="text-xs text-muted-foreground">{t(`${KEY}.note`)}</p> : null}
        {none ? (
          <p className="text-muted-foreground">{t(`${KEY}.none`)}</p>
        ) : (
          <Collapsible
            open={open}
            onOpenChange={(next) => {
              setOpen(next);
              if (next) setAsked(true);
            }}
            className="flex min-w-0 flex-col gap-2"
          >
            <CollapsibleTrigger asChild>
              <Button type="button" variant="ghost" size="sm" className="self-start max-md:h-11">
                {open ? <ChevronDown aria-hidden="true" /> : <ChevronRight aria-hidden="true" />}
                {t(open ? `${KEY}.hide` : `${KEY}.show`)}
              </Button>
            </CollapsibleTrigger>
            <CollapsibleContent className="flex min-w-0 flex-col gap-2">{body}</CollapsibleContent>
          </Collapsible>
        )}
      </>
    );
  }

  return (
    <div data-slot="update-log" className="flex min-w-0 flex-col gap-2" {...focusKeeper}>
      <h3
        ref={heading}
        tabIndex={-1}
        className="rounded-sm text-sm font-semibold focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
      >
        {t(`${KEY}.heading`)}
      </h3>
      {content}
    </div>
  );
}
