// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery, useQueryClient } from "@tanstack/react-query";
import { CircleCheck } from "lucide-react";
import { type ReactNode, type RefObject, useEffect, useId, useRef, useState } from "react";

import {
  HeldByUpdate,
  type ReadinessInfo,
  readinessQuery,
  type SelfUpdateInfo,
  selfUpdateQuery,
} from "@/api/selfupdate";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Skeleton } from "@/components/ui/skeleton";
import { Spinner } from "@/components/ui/spinner";
import { UpdateProgressLink } from "@/features/settings/about-shared";
import { CHECK_IDS, readinessStatus } from "@/features/settings/readiness-status";
import { ReleaseNotes } from "@/features/settings/release-notes";
import { UpdateConsequences, Warning } from "@/features/settings/update-consequences";
import {
  DownloadButton,
  UpdateDownload,
  useUpdateDownload,
} from "@/features/settings/update-download";
import {
  Item as CheckItem,
  useCheckAgain,
  useUpdateButton,
} from "@/features/settings/update-readiness";
import { useRestPlan, WhatElseGetsUpdated } from "@/features/settings/update-rest";
import { UpdateStart, useUpdateStart } from "@/features/settings/update-start";
import { reasonKey, refusalKey } from "@/features/settings/update-words";
import { focusUpdatingCard } from "@/features/settings/updating-overlay";
import { useT } from "@/i18n/use-t";
import { formatAbsolute } from "@/lib/format";

// The dialog of a one-click update: what will happen, what else is updated, what is lost if it goes
// wrong, the checks, the download and the password (SELF-03, SELF-09, FLEET-01; D-09, D-42, D-46;
// Phase 54 D-08, D-45). Opening it reads readiness, the state and the list of what else is updated,
// and sends nothing else: no download and no update starts by itself.

const KEY = "settings.about.update.dialog";
const DOWNLOAD = "settings.about.update.download";
const READINESS = "settings.about.readiness";
const VIEW_PROGRESS = "settings.about.update.button.viewProgress";

// Buttons are 44px high under 768px.
const TOUCH = "h-11 md:h-8";

export type Stage =
  | "loading" // row 1
  | "failed" // row 2
  | "noTarget" // row 3
  | "running" // row 4
  | "starting" // row 5
  | "downloading" // row 6
  | "unavailable" // row 7
  | "download" // row 8
  | "blocked" // row 9
  | "listLoading" // row 9a
  | "listFailed" // row 9b
  | "password"; // row 10

export interface StageInput {
  // The readiness answer that was read for this dialog, or undefined while there is none.
  readiness: ReadinessInfo | undefined;
  // Its last read failed.
  failed: boolean;
  // Its last read was refused because TierPlan is being updated.
  held: boolean;
  state: SelfUpdateInfo | undefined;
  // The list of what else gets updated, of the release on offer.
  list: "loading" | "failed" | "ready";
  // The request that starts the update is out.
  starting?: boolean;
  // What a refused start says that no read does: an update runs, or there is no way to start one
  // from here.
  refused?: "running" | "closed";
}

// The stage of the dialog, after the UI spec's table: the first row that holds wins. Two things stand
// before it: a start that is out keeps the dialog as it was pressed, whatever a read says meanwhile,
// and a read that was refused for an update tells of that update, not of a failure.
export function stageOf({
  readiness,
  failed,
  held,
  state,
  list,
  starting,
  refused,
}: StageInput): Stage {
  if (starting) return "starting";
  if (held || refused === "running") return "running";
  if (failed) return "failed";
  if (!readiness) return "loading";
  if (readiness.noTarget !== "") return "noTarget";
  if (state?.inProgress) return "running";
  if (state?.download?.state === "running") return "downloading";
  const check = (id: string) => readiness.checks.find((c) => c.id === id);
  const passed = (id: string) => check(id)?.state === "passed";
  if (
    refused === "closed" ||
    !passed("socket") ||
    !passed("verified") ||
    readiness.capability !== "yes"
  ) {
    return "unavailable";
  }
  const pulled = check("pulled");
  if (pulled?.state === "failed" && pulled.reason === "not_pulled") return "download";
  const clear = CHECK_IDS.every(passed) && readiness.checks.every((c) => c.state === "passed");
  if (!clear) return "blocked";
  // Nothing starts before a person has seen what the start covers.
  if (list === "failed") return "listFailed";
  return list === "ready" ? "password" : "listLoading";
}

// The two shapes in which TierPlan is a swarm service.
const SWARM_SHAPES: ReadonlySet<string> = new Set(["swarm_stack", "swarm_service"]);

// The stages in which an update can still be started from here, at once or after something: what
// else gets updated is drawn in them.
const WITH_REST: ReadonlySet<Stage> = new Set([
  "loading",
  "starting",
  "downloading",
  "download",
  "blocked",
  "listLoading",
  "listFailed",
  "password",
]);

// The stages in which the checks are drawn. In the others there is nothing to check for.
const WITH_CHECKS: ReadonlySet<Stage> = new Set([...WITH_REST, "unavailable"]);

function Fact({ name, mono, children }: { name: string; mono?: boolean; children: ReactNode }) {
  const t = useT();
  return (
    <>
      <dt className="text-muted-foreground">{t(`${KEY}.${name}`)}</dt>
      <dd className={mono ? "min-w-0 font-mono text-xs break-all" : "min-w-0 wrap-anywhere"}>
        {children}
      </dd>
    </>
  );
}

// One line when all passed. Otherwise the checks that did not pass, failed first, as Update
// readiness draws them. It has no request of its own: it follows the dialog's readiness read.
function Checks({
  readiness,
  without,
  reading,
  onAgain,
}: {
  readiness: ReadinessInfo | undefined;
  // A check that the dialog tells of in another way.
  without?: string;
  reading: boolean;
  onAgain: () => void;
}) {
  const t = useT();
  // The button that downloads is in this dialog, so no line sends a person to the one that opened it.
  const open = readiness
    ? readinessStatus(readiness, "hidden").checks.filter((c) => c.state !== "passed")
    : [];
  const listed = open.filter((c) => c.id !== without);
  // With nothing left to list it can't be said that all passed either.
  if (listed.length === 0 && open.length > 0) return null;
  let body: ReactNode;
  if (!readiness) {
    body = (
      <div aria-busy="true" className="flex flex-col gap-3">
        {[0, 1, 2].map((n) => (
          <Skeleton key={n} className="h-5 w-full" />
        ))}
      </div>
    );
  } else if (listed.length === 0) {
    body = (
      <p className="flex gap-2 text-muted-foreground">
        <CircleCheck aria-hidden="true" className="mt-0.5 size-4 shrink-0" />
        {t(`${KEY}.allPassed`)}
      </p>
    );
  } else {
    body = (
      <>
        <ul className="flex flex-col gap-3">
          {listed.map((check) => (
            <CheckItem key={check.id} check={check} />
          ))}
        </ul>
        <Button
          type="button"
          variant="ghost"
          className={`${TOUCH} self-start`}
          aria-disabled={reading || undefined}
          onClick={onAgain}
        >
          {reading ? <Spinner aria-hidden="true" /> : null}
          {t(reading ? `${READINESS}.checking` : `${READINESS}.again`)}
        </Button>
      </>
    );
  }
  return (
    <div data-slot="update-checks" className="flex flex-col gap-2">
      <h3 className="font-semibold">{t(`${KEY}.checksHeading`)}</h3>
      {body}
    </div>
  );
}

// The release the dialog shows. It begins as the version of the button that was pressed. changed
// stays until the person presses the start again, and turn counts each change.
function useShownTarget(
  pressed: string,
  readiness: ReadinessInfo | undefined,
  onChange: () => void,
) {
  const [shown, setShown] = useState({
    version: pressed,
    confirmation: "",
    changed: false,
    turn: 0,
  });
  const target = readiness?.target;
  if (target) {
    const another = target.version !== shown.version;
    const confirmation = readiness.confirmation;
    if (another || (confirmation !== "" && confirmation !== shown.confirmation)) {
      // The same version under another digest is another release too.
      const changed = another || shown.confirmation !== "";
      setShown({
        version: target.version,
        confirmation,
        changed: shown.changed || changed,
        turn: shown.turn + (changed ? 1 : 0),
      });
      if (changed) onChange();
    }
  }
  return { ...shown, seen: () => setShown((last) => ({ ...last, changed: false })) };
}

interface FlowProps {
  // The version of the button that was pressed.
  pressed: string;
  // The version that runs.
  from: string;
  // A release check is running, so notes may be on their way.
  checking: boolean;
  // The dialog was shown again because the start that was pressed did not begin.
  notStarted?: boolean;
  onClose: () => void;
  // Set while the request that starts the update is out.
  sending: RefObject<boolean>;
  // The dialog itself, which takes the focus when nothing in it should have it.
  content: RefObject<HTMLDivElement | null>;
}

// Everything inside the dialog. It is mounted when the dialog opens and dropped when it closes.
function Flow({ pressed, from, checking, notStarted, onClose, sending, content }: FlowProps) {
  const t = useT();
  const client = useQueryClient();
  // Said until the person does something about it.
  const [untold, setUntold] = useState(notStarted ?? false);
  // A download can have begun on another page since the state was read.
  useEffect(() => {
    void client.invalidateQueries({ queryKey: selfUpdateQuery.queryKey });
  }, [client]);
  const readiness = useQuery(readinessQuery);
  const state = useQuery(selfUpdateQuery);
  const button = useUpdateButton();
  const { announcement, press } = useCheckAgain(readiness, button);

  // What was read before the dialog was opened is not drawn.
  const read = readiness.isFetchedAfterMount;
  const held = read && readiness.error instanceof HeldByUpdate;
  const failed =
    read && !held && (readiness.isError || (!readiness.data && readiness.errorUpdateCount > 0));
  const answer = read && !failed ? readiness.data : undefined;
  const confirmation = answer?.confirmation ?? "";
  const start = useUpdateStart({ confirmation, shape: answer?.shape, sending, onStarted: onClose });
  const { refusal, pending } = start;
  const { version, changed, turn, seen } = useShownTarget(pressed, answer, start.forget);
  const rest = useRestPlan(turn);
  // As of readiness: what was read before the dialog was opened is not drawn.
  const restRead = rest.isFetchedAfterMount;
  const restHeld = restRead && rest.error instanceof HeldByUpdate;
  const restFailed =
    restRead && !restHeld && (rest.isError || (!rest.data && rest.errorUpdateCount > 0));
  const plan = restRead && !restHeld && !restFailed ? rest.data : undefined;
  const download = useUpdateDownload({ state: state.data, version });

  // The checks that a refused start carries are the ones shown, until a person asks again.
  const checked = answer && refusal?.checks ? { ...answer, checks: refusal.checks } : answer;
  const stage = stageOf({
    readiness: checked,
    failed,
    held: held || restHeld,
    state: download.state,
    list: restFailed ? "failed" : plan ? "ready" : "loading",
    starting: pending,
    refused: refusal?.closes,
  });
  const reading = readiness.isFetching;
  // What could not be read of the install is not told as what the install cannot do. A socket that is
  // refused is told by its own check.
  const unread =
    stage === "unavailable" &&
    answer !== undefined &&
    answer.capability !== "yes" &&
    answer.capability !== "no" &&
    answer.checks.find((c) => c.id === "socket")?.state !== "failed";
  // With no check listed there is no button under the checks to ask again with.
  const noneListed =
    checked !== undefined &&
    readinessStatus(checked, "hidden").checks.every((c) => c.state === "passed");
  const askAgain = stage === "failed" || (unread && noneListed);
  const progress = state.data?.progress;
  // The version of an update that is stopped, which a start would close (D-45).
  const stopped = progress?.state === "halted" ? progress.to : undefined;
  const rolledBack = answer?.target?.rolledBack;
  const image = answer?.target?.image;
  const form = useId();
  const withPassword = stage === "password" || stage === "starting";
  const downloading = stage === "downloading";
  const downloads = downloading || stage === "download";
  // Where the person still decides whether to leave the running version.
  const keeps = withPassword || ["download", "listLoading", "listFailed"].includes(stage);

  const close = useRef<HTMLButtonElement>(null);
  const update = useRef<HTMLButtonElement>(null);
  const alert = useRef<HTMLDivElement>(null);
  // Once the page shows a refusal, the focus goes where it sends it, and readiness is read again.
  // The effect runs once for each refusal.
  const told = useRef<typeof refusal>(null);
  useEffect(() => {
    if (!refusal || told.current === refusal) return;
    told.current = refusal;
    const target = {
      field: () => start.field.current,
      alert: () => alert.current,
      close: () => close.current,
      start: () => update.current ?? start.field.current,
    }[refusal.focus]();
    target?.focus();
    start.reread(refusal);
  });

  // What is told of a download: once when one runs and once at its end.
  const [said, setSaid] = useState("");
  useEffect(() => {
    if (download.active) setSaid(t(`${DOWNLOAD}.downloading`, { version }));
  }, [download.active, version, t]);
  // The end of a download sends nothing. The focus goes on to what is asked of the person now.
  const ended = useRef<typeof download.end>(null);
  useEffect(() => {
    const end = download.end;
    if (!end || download.active || ended.current === end) return;
    ended.current = end;
    if (end.state === "done") {
      const password = stage === "password";
      setSaid(t(`${DOWNLOAD}.${password ? "finishedPassword" : "finished"}`));
      (password ? start.field : content).current?.focus();
    } else {
      setSaid(end.state === "cancelled" ? t(`${DOWNLOAD}.cancelled`) : "");
      if (!content.current?.contains(document.activeElement)) content.current?.focus();
    }
  });

  const again = () => {
    if (pending) return;
    setUntold(false);
    start.forget();
    download.forget();
    setSaid("");
    press();
  };
  // Its words say that nothing was started, so it is not drawn while the start is out.
  const alertKey = pending
    ? null
    : refusal?.at === "alert"
      ? refusal.key
      : changed
        ? refusalKey("offer_changed")
        : untold
          ? "settings.about.update.waiting.notStarted"
          : null;

  let block: ReactNode = null;
  if (stage === "failed") {
    block = (
      <Alert variant="destructive">
        <AlertDescription>{t(`${KEY}.notChecked`)}</AlertDescription>
      </Alert>
    );
  } else if (stage === "running" && refusal?.closes !== "running") {
    block = <p>{t(`${KEY}.inProgress`)}</p>;
  } else if (unread) {
    block = <p>{t(`${KEY}.installUnread`)}</p>;
  } else if (stage === "unavailable" && answer?.capability === "no") {
    block = <p>{t(`${KEY}.notOneClick`)}</p>;
  } else if (downloads) {
    block = <UpdateDownload download={download} running={downloading} version={version} />;
  } else if (withPassword) {
    block = (
      // A field of its own for each release: nothing typed for another one can be sent.
      <UpdateStart
        key={start.sentWith ?? confirmation}
        id={form}
        fieldRef={start.field}
        pending={pending}
        error={refusal?.at === "field" ? refusal.key : undefined}
        onSubmit={(event) => {
          seen();
          setUntold(false);
          start.submit(event, version);
        }}
      />
    );
  }

  return (
    <>
      <DialogHeader>
        <DialogTitle className="text-base leading-6 font-semibold wrap-anywhere">
          {t(`${KEY}.title`, { version })}
        </DialogTitle>
        <DialogDescription className="sr-only">{t(`${KEY}.description`)}</DialogDescription>
      </DialogHeader>
      <div
        data-slot="update-body"
        className="-mx-4 flex min-h-0 flex-col gap-4 overflow-y-auto px-4 wrap-anywhere"
      >
        {stage === "noTarget" ? (
          <p>{t(`${KEY}.noTarget`)}</p>
        ) : (
          <>
            {stopped ? (
              <Warning>
                <p>{t(`${KEY}.stopped.stopped`, { previous: stopped })}</p>
                <p>{t(`${KEY}.stopped.closes`)}</p>
                <p>{t(`${KEY}.stopped.back`, { version })}</p>
                <UpdateProgressLink
                  label={t(`${KEY}.stopped.view`)}
                  // Nothing is left while the start is out.
                  onClick={(event) => (sending.current ? event.preventDefault() : onClose())}
                />
              </Warning>
            ) : null}
            {rolledBack ? (
              <Warning>
                <p>
                  {t(`${KEY}.rolledBack`, {
                    version,
                    date: formatAbsolute(rolledBack.at),
                    // The record of that rollback does not say what was updated: it was this
                    // install, so the words follow its shape.
                    reason: t(reasonKey(rolledBack.reason, SWARM_SHAPES.has(answer?.shape ?? ""))),
                  })}
                </p>
              </Warning>
            ) : null}
            <dl className="grid grid-cols-[8rem_1fr] gap-x-4 gap-y-2">
              <Fact name="runningNow">{from}</Fact>
              <Fact name="newVersion">{version}</Fact>
              {image ? (
                <Fact name="image" mono>
                  {image}
                </Fact>
              ) : null}
            </dl>
            <ReleaseNotes
              offer={version}
              checking={checking}
              separator={false}
              regionClassName="max-h-48"
            />
            {WITH_REST.has(stage) ? (
              <WhatElseGetsUpdated
                plan={plan}
                failed={restFailed}
                reading={reading || rest.isFetching}
                onAgain={again}
              />
            ) : null}
            <UpdateConsequences
              version={version}
              from={from}
              shape={answer?.shape}
              fileAfter={answer?.fileAfter}
            />
            {WITH_CHECKS.has(stage) ? (
              <Checks
                readiness={checked}
                without={downloads ? "pulled" : undefined}
                reading={reading}
                onAgain={again}
              />
            ) : null}
          </>
        )}
        {alertKey ? (
          <Alert ref={alert} tabIndex={-1} variant="destructive">
            <AlertDescription>
              {t(alertKey, { version })}
              {alertKey === refusalKey("rollout_running") ? (
                <UpdateProgressLink label={t(VIEW_PROGRESS)} onClick={onClose} />
              ) : null}
            </AlertDescription>
          </Alert>
        ) : null}
        {block}
      </div>
      <span role="status" aria-live="polite" className="sr-only">
        {stage === "loading" ? t(`${READINESS}.announce.checking`) : said || announcement}
      </span>
      <DialogFooter className="shrink-0">
        <Button
          ref={close}
          type="button"
          variant="outline"
          className={TOUCH}
          // The one button that is disabled while a request is out: nothing can be taken back here.
          disabled={pending}
          onClick={onClose}
        >
          {keeps ? t(`${KEY}.keep`, { from }) : t(`${KEY}.close`)}
        </Button>
        {downloads ? (
          <DownloadButton download={download} running={downloading} version={version} />
        ) : null}
        {askAgain ? (
          <Button
            type="button"
            variant="outline"
            className={TOUCH}
            aria-disabled={reading || undefined}
            onClick={again}
          >
            {reading ? <Spinner aria-hidden="true" /> : null}
            {t(reading ? `${READINESS}.checking` : `${READINESS}.again`)}
          </Button>
        ) : null}
        {withPassword ? (
          <Button
            ref={update}
            type="submit"
            form={form}
            className={TOUCH}
            aria-disabled={pending || undefined}
          >
            {pending ? <Spinner aria-hidden="true" /> : null}
            {t(
              pending
                ? "settings.about.update.start.starting"
                : "settings.about.update.start.updateNow",
            )}
          </Button>
        ) : null}
      </DialogFooter>
    </>
  );
}

export function UpdateDialog({
  open,
  returnFocus,
  onClose,
  ...flow
}: Omit<FlowProps, "sending" | "content"> & {
  open: boolean;
  // Puts the focus back where the dialog was opened from.
  returnFocus: () => void;
}) {
  const content = useRef<HTMLDivElement>(null);
  const sending = useRef(false);
  return (
    <Dialog
      open={open}
      // Escape and a click outside close it, except while the start is out.
      onOpenChange={(next) => {
        if (!next && !sending.current) onClose();
      }}
    >
      <DialogContent
        ref={content}
        showCloseButton={false}
        className="flex max-h-[calc(100svh-2rem)] flex-col sm:max-w-lg"
        // The focus goes to the dialog itself, so that its title is read; Tab reaches the first
        // control.
        onOpenAutoFocus={(event) => {
          event.preventDefault();
          content.current?.focus();
        }}
        onCloseAutoFocus={(event) => {
          event.preventDefault();
          // The waiting screen takes it when the dialog closes for a start.
          if (!focusUpdatingCard()) returnFocus();
        }}
      >
        <Flow {...flow} onClose={onClose} sending={sending} content={content} />
      </DialogContent>
    </Dialog>
  );
}
