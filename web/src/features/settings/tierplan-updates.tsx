// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { type UseQueryResult, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useRouter } from "@tanstack/react-router";
import {
  type ReactNode,
  type RefObject,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
} from "react";

import {
  type CheckReleasesResult,
  checkReleases,
  type ReleaseState,
  readReleasesAgain,
  refreshReleaseNews,
  releasesQuery,
  showReleaseState,
  skipRelease,
  undoSkip,
} from "@/api/releases";
import { tellUpdateNotStarted, useUpdateNotStarted } from "@/api/selfupdate";
import { RelativeTime } from "@/components/relative-time";
import { Button } from "@/components/ui/button";
import { Separator } from "@/components/ui/separator";
import { Skeleton } from "@/components/ui/skeleton";
import { Spinner } from "@/components/ui/spinner";
import { rich } from "@/features/https/sentence";
import { LoadFailed, linkClass } from "@/features/settings/about-shared";
import {
  ReleaseCheckSwitch,
  ReleaseCheckSwitchLoading,
} from "@/features/settings/release-check-switch";
import { ReleaseNotes } from "@/features/settings/release-notes";
import { type ReleaseStatus, releaseStatus } from "@/features/settings/release-status";
import { UpdateButton, UpdateLine, useUpdateButtonView } from "@/features/settings/update-button";
import { UpdateDialog } from "@/features/settings/update-dialog";
import { useLeaving } from "@/features/settings/use-focus-keeper";
import { usePermission } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";
import { toastError, toastInfo, toastSuccess } from "@/lib/toast";
import { cn } from "@/lib/utils";

declare const __TIERPLAN_SOURCE_URL__: string;

const KEY = "settings.about.updates";
// The section's id, which the bell's link names in the address.
const ANCHOR = "tierplan-updates";

// How to upgrade, on the main branch, which holds the docs of what is released. It is built from the
// build's own source URL and a fixed path, never from anything the server sends.
const UPGRADE_DOCS = `${__TIERPLAN_SOURCE_URL__}/blob/main/docs/upgrade.md`;

// The buttons that can go away under a person who has the focus on them: those of the action row,
// and the switch's Save.
type Action = "update" | "check" | "skip" | "undo" | "save";

// What an action button needs to hand its focus on: a button that leaves the page while it has the
// focus says which it was.
interface Handover {
  lost: RefObject<Action | null>;
  buttonRef: RefObject<HTMLButtonElement | null>;
}

// A button that has one request out at a time and keeps the focus while it is: aria-disabled, not
// disabled.
function ActionButton<Result>({
  action,
  label,
  busyLabel = label,
  ariaLabel,
  running = false,
  run,
  onPress,
  onDone,
  lost,
  buttonRef,
}: Handover & {
  action: Action;
  label: string;
  busyLabel?: string;
  ariaLabel?: string;
  // Busy for a reason of the server's, with no request of this button's out.
  running?: boolean;
  run: () => Promise<Result>;
  onPress?: () => void;
  onDone: (result: Result) => Promise<void>;
}) {
  // Set at the press itself: the mutation's own pending flag reaches the button one render later,
  // and a double click must send one request.
  const sending = useRef(false);
  const request = useMutation({
    mutationFn: run,
    onSuccess: onDone,
    onSettled: () => {
      sending.current = false;
    },
  });
  const busy = request.isPending || running;
  const press = () => {
    if (busy || sending.current) return;
    sending.current = true;
    onPress?.();
    request.mutate();
  };
  useLeaving(buttonRef, () => {
    lost.current = action;
  });
  return (
    <Button
      ref={buttonRef}
      type="button"
      variant="outline"
      className="h-11 md:h-8"
      aria-label={ariaLabel}
      aria-disabled={busy || undefined}
      onClick={press}
    >
      {busy ? <Spinner aria-hidden="true" /> : null}
      {busy ? busyLabel : label}
    </Button>
  );
}

function CheckNow({
  checking,
  onPress,
  onAnswer,
  ...handover
}: Handover & {
  checking: boolean;
  onPress: () => void;
  onAnswer: (result: CheckReleasesResult) => void;
}) {
  const t = useT();
  const client = useQueryClient();
  const done = async (result: CheckReleasesResult) => {
    onAnswer(result);
    switch (result.kind) {
      case "ok":
        await showReleaseState(client, result.state);
        return;
      case "limited":
        // The check that used up the minute may be one this page has not seen.
        toastInfo(t(`${KEY}.checkLimited`));
        break;
      case "off":
        toastInfo(t(`${KEY}.checkOff`));
        break;
      default:
        toastError(t(`${KEY}.checkFailed`));
    }
    await readReleasesAgain(client);
  };
  return (
    <ActionButton
      {...handover}
      action="check"
      label={t(`${KEY}.checkNow`)}
      busyLabel={t(`${KEY}.checkingButton`)}
      running={checking}
      run={checkReleases}
      onPress={onPress}
      onDone={done}
    />
  );
}

// The toast of a skip or an undo that did not go through.
function failureToast(t: ReturnType<typeof useT>, kind: "error" | "off" | "unreachable") {
  toastError(t(kind === "unreachable" ? "common.errors.unreachable" : "common.mutationFailed"));
}

// Skip this version needs no confirmation: Undo takes it back (D-29). The answer carries the version
// it was asked for: a read can bring another one to the page while the request is out, and the toast
// is about the one that was pressed. Undo does the same.
function Skip({ version, ...handover }: Handover & { version: string }) {
  const t = useT();
  const client = useQueryClient();
  return (
    <ActionButton
      {...handover}
      action="skip"
      label={t(`${KEY}.skip`)}
      run={async () => ({ asked: version, result: await skipRelease(version) })}
      onDone={async ({ asked, result }) => {
        if (result.kind === "ok") {
          await showReleaseState(client, result.state);
          toastSuccess(t(`${KEY}.skipped`, { version: asked }));
          return;
        }
        if (result.kind === "notOffered") {
          toastInfo(t(`${KEY}.notOfferedNow`, { version: asked }));
        } else failureToast(t, result.kind);
        await readReleasesAgain(client);
      }}
    />
  );
}

function Undo({ version, ...handover }: Handover & { version: string }) {
  const t = useT();
  const client = useQueryClient();
  return (
    <ActionButton
      {...handover}
      action="undo"
      label={t(`${KEY}.undo`)}
      ariaLabel={t(`${KEY}.undoAria`, { version })}
      run={async () => ({ asked: version, result: await undoSkip(version) })}
      onDone={async ({ asked, result }) => {
        if (result.kind === "ok") {
          await showReleaseState(client, result.state);
          toastSuccess(t(`${KEY}.undone`, { version: asked }));
          return;
        }
        if (result.kind === "notSkipped") toastInfo(t(`${KEY}.notSkippedNow`));
        else failureToast(t, result.kind);
        await readReleasesAgain(client);
      }}
    />
  );
}

// The muted line under the sentence. A skip names who and when.
function Detail({ detail }: { detail: NonNullable<ReleaseStatus["detail"]> }) {
  const t = useT();
  const values =
    detail.at === undefined
      ? (detail.values ?? {})
      : {
          user: <span>{detail.values?.user}</span>,
          time: <RelativeTime value={detail.at} />,
        };
  return <p className="break-words text-muted-foreground">{rich(t, detail.key, values)}</p>;
}

// The line of a failed check: quiet, with no alert, however long it goes on (D-23).
function Failed({ failed }: { failed: NonNullable<ReleaseStatus["failed"]> }) {
  const t = useT();
  const reason = <span>{t(failed.reason.key)}</span>;
  const values: Parameters<typeof rich>[2] =
    failed.lastOkAt === null
      ? { reason }
      : { reason, time: <RelativeTime value={failed.lastOkAt} /> };
  return <p className="break-words">{rich(t, failed.key, values)}</p>;
}

function Fact({ name, children }: { name: string; children: ReactNode }) {
  const t = useT();
  return (
    <>
      <dt className="text-muted-foreground">{t(`${KEY}.${name}`)}</dt>
      <dd className="min-w-0 break-words">{children}</dd>
    </>
  );
}

// What releaseStatus returned, drawn. Which row it is was decided there.
function Answer({
  state,
  heading,
  onCheckPress,
  onCheckAnswer,
  updateButton,
  onUpdate,
}: {
  state: ReleaseState;
  heading: RefObject<HTMLHeadingElement | null>;
  updateButton: RefObject<HTMLButtonElement | null>;
  onUpdate: (version: string) => void;
  onCheckPress: () => void;
  onCheckAnswer: (result: CheckReleasesResult) => void;
}) {
  const t = useT();
  const canWrite = usePermission("settings.write");
  const status = releaseStatus(state, canWrite);
  const { facts, failed, notOffered, actions } = status;
  const lost = useRef<Action | null>(null);
  const checkButton = useRef<HTMLButtonElement>(null);
  const skipButton = useRef<HTMLButtonElement>(null);
  const undoButton = useRef<HTMLButtonElement>(null);
  const update = useUpdateButtonView(
    state.offer ? { version: state.offer.version, skipped: state.skip != null } : null,
  );
  // A button that left with the focus hands it on once the new one is in the document: Skip and
  // Undo to each other, and otherwise to the heading, so that it is never lost to the page.
  useLayoutEffect(() => {
    const was = lost.current;
    if (was === null) return;
    lost.current = null;
    const other = was === "skip" ? undoButton : was === "undo" ? skipButton : null;
    (other?.current ?? heading.current)?.focus();
  });
  return (
    <>
      <div className="flex flex-col gap-1">
        <p className="font-semibold">{t(status.sentence.key, status.sentence.values)}</p>
        {status.detail ? <Detail detail={status.detail} /> : null}
      </div>
      <dl className="grid max-w-xl grid-cols-[8rem_1fr] gap-x-4 gap-y-2">
        <Fact name="running">{facts.running}</Fact>
        {facts.latest === null ? null : <Fact name="latest">{facts.latest}</Fact>}
        {facts.lastChecked === null ? null : (
          <Fact name="lastChecked">
            {facts.lastChecked.at === null ? (
              t(`${KEY}.never`)
            ) : (
              <RelativeTime value={facts.lastChecked.at} />
            )}
          </Fact>
        )}
      </dl>
      {failed || notOffered ? (
        <div className="flex flex-col gap-1 text-muted-foreground">
          {failed ? <Failed failed={failed} /> : null}
          {notOffered ? (
            <p className="break-words">{t(notOffered.key, notOffered.values)}</p>
          ) : null}
        </div>
      ) : null}
      {actions.checkNow || actions.upgrade ? (
        <div className="flex flex-wrap items-center gap-2">
          {update.kind === "button" ? (
            <UpdateButton
              version={update.version}
              onOpen={onUpdate}
              onLeave={() => {
                lost.current = "update";
              }}
              buttonRef={updateButton}
            />
          ) : null}
          {actions.checkNow ? (
            <CheckNow
              checking={state.checking}
              onPress={onCheckPress}
              onAnswer={onCheckAnswer}
              lost={lost}
              buttonRef={checkButton}
            />
          ) : null}
          {actions.skip === null ? null : (
            <Skip key="skip" version={actions.skip} lost={lost} buttonRef={skipButton} />
          )}
          {actions.undo === null ? null : (
            <Undo key="undo" version={actions.undo} lost={lost} buttonRef={undoButton} />
          )}
          {actions.upgrade ? (
            <a
              href={UPGRADE_DOCS}
              target="_blank"
              rel="noopener noreferrer"
              aria-label={t(`${KEY}.howToUpgradeAria`)}
              className={cn(linkClass, "inline-flex h-11 items-center md:h-8")}
            >
              {t(`${KEY}.howToUpgrade`)}
            </a>
          ) : null}
        </div>
      ) : null}
      <UpdateLine view={update} />
      {status.switch ? (
        <>
          <Separator />
          <ReleaseCheckSwitch
            state={state}
            onSaveLost={() => {
              lost.current = "save";
            }}
          />
        </>
      ) : null}
      {status.notes && state.offer ? (
        <ReleaseNotes offer={state.offer.version} checking={state.checking} />
      ) : null}
    </>
  );
}

function Body({
  releases,
  ...answer
}: {
  releases: UseQueryResult<ReleaseState>;
  heading: RefObject<HTMLHeadingElement | null>;
  onCheckPress: () => void;
  onCheckAnswer: (result: CheckReleasesResult) => void;
  updateButton: RefObject<HTMLButtonElement | null>;
  onUpdate: (version: string) => void;
}) {
  const t = useT();
  // A later read that fails keeps the last answer on the page.
  if (releases.data) return <Answer state={releases.data} {...answer} />;
  if (releases.isError) {
    return (
      <LoadFailed
        message={t(`${KEY}.loadFailed`)}
        retry={t(`${KEY}.retry`)}
        busy={releases.isFetching}
        onRetry={() => void releases.refetch()}
        buttonClassName="max-md:min-h-11"
      />
    );
  }
  return (
    <>
      <div aria-busy="true" className="flex max-w-xl flex-col gap-2">
        <span className="sr-only" role="status">
          {t(`${KEY}.loading`)}
        </span>
        <Skeleton className="h-5 w-2/3" />
        <Skeleton className="h-5 w-1/2" />
      </div>
      <Separator />
      <ReleaseCheckSwitchLoading />
    </>
  );
}

// What a screen reader is told of a check the person started with Check now: once when it starts and
// once when it ends. A check the server started by itself is silent, the one that saving the switch
// starts included, and so is one that ended with no result, cut short by turning the check off or by
// a restart of the server: it did not finish. Whoever started it, the bell and the notes are read
// again when it ends, since the offer can be there before they are complete. So they are when a whole
// check went by between two reads of the state.
function useCheckAnnouncements(state: ReleaseState | undefined) {
  const t = useT();
  const client = useQueryClient();
  const canWrite = usePermission("settings.write");
  const [announcement, setAnnouncement] = useState("");
  // Set while a check this person started is still running.
  const awaited = useRef(false);
  // When the last check had ended at the press of Check now. It is taken from the page and not from
  // the answer: a check that is joined can have stored its result before it, with its notes to come.
  const pressedAfter = useRef<string | undefined>(undefined);
  const last = useRef(state);

  const finished = (now: ReleaseState) => {
    if (!now.enabled || now.lastCheckAt === pressedAfter.current) {
      setAnnouncement("");
      return;
    }
    const { sentence, failed } = releaseStatus(now, canWrite);
    setAnnouncement(
      failed
        ? t(`${KEY}.announce.failed`, { reason: t(failed.reason.key) })
        : t(`${KEY}.announce.finished`, { sentence: t(sentence.key, sentence.values) }),
    );
  };

  useEffect(() => {
    const before = last.current;
    last.current = state;
    // Nothing said of an earlier check stays while the check is off: it can name an offer (D-20).
    if (state?.enabled === false) setAnnouncement("");
    if (!state || state.checking || !before) return;
    if (!before.checking && before.lastCheckAt === state.lastCheckAt) return;
    void refreshReleaseNews(client);
    if (awaited.current) finished(state);
    awaited.current = false;
  });

  return {
    announcement,
    onPress: () => {
      pressedAfter.current = state?.lastCheckAt;
      setAnnouncement(t(`${KEY}.sentence.checking`));
    },
    onAnswer: (result: CheckReleasesResult) => {
      if (result.kind !== "ok") setAnnouncement("");
      else if (result.state.checking) awaited.current = true;
      else finished(result.state);
    },
  };
}

// A person who arrives at #tierplan-updates, from the bell or a link, is put on this section: it
// comes into view and its heading takes the focus. The router tells of every navigation that ended,
// one to the same address again included. The state is read then, since the bell can know of a
// release before a page that was open already does. Outside a router there is no address to arrive by.
function useArrival(
  section: RefObject<HTMLElement | null>,
  heading: RefObject<HTMLHeadingElement | null>,
) {
  const router = useRouter({ warn: false });
  const client = useQueryClient();
  useEffect(() => {
    if (!router) return;
    const arrive = () => {
      if (router.state.location.hash !== ANCHOR) return;
      section.current?.scrollIntoView({ block: "start" });
      heading.current?.focus({ preventScroll: true });
      // A read that is out already, as on a first load, is not sent twice.
      void client.invalidateQueries(
        { queryKey: releasesQuery.queryKey, exact: true },
        { cancelRefetch: false },
      );
    };
    arrive();
    return router.subscribe("onResolved", arrive);
  }, [router, client, section, heading]);
}

// The "TierPlan updates" section of Settings > About (REL-04, D-22): whether a newer TierPlan is on
// offer, and what an instance admin can do about it (D-25). The heading and the description depend
// on no request, so a hash link lands on them on first paint.
export function TierPlanUpdates() {
  const t = useT();
  const canWrite = usePermission("settings.write");
  const section = useRef<HTMLElement>(null);
  const heading = useRef<HTMLHeadingElement>(null);
  useArrival(section, heading);
  const releases = useQuery(releasesQuery);
  const updateButton = useRef<HTMLButtonElement>(null);
  // The version stays after the dialog closed, for the moment it takes to leave the page.
  const [dialog, setDialog] = useState({ open: false, version: "", notStarted: false });
  // A start that got no answer and did not begin brings the dialog back, which says so.
  const notStarted = useUpdateNotStarted();
  useEffect(() => {
    if (notStarted === null) return;
    setDialog({ open: true, version: notStarted, notStarted: true });
    tellUpdateNotStarted(null);
  }, [notStarted]);
  const check = useCheckAnnouncements(releases.data);
  return (
    <section
      ref={section}
      id="tierplan-updates"
      aria-labelledby="tierplan-updates-heading"
      className="flex min-w-0 scroll-mt-4 flex-col gap-4 text-sm"
    >
      <div className="flex flex-col gap-1">
        <h2
          ref={heading}
          id="tierplan-updates-heading"
          tabIndex={-1}
          className="rounded-sm text-base font-semibold focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
        >
          {t(`${KEY}.heading`)}
        </h2>
        <p className="text-xs text-muted-foreground">{t(`${KEY}.description`)}</p>
        {canWrite ? null : (
          <p className="text-muted-foreground">{t("settings.general.readOnly")}</p>
        )}
      </div>
      <Body
        releases={releases}
        heading={heading}
        onCheckPress={check.onPress}
        onCheckAnswer={check.onAnswer}
        updateButton={updateButton}
        onUpdate={(version) => setDialog({ open: true, version, notStarted: false })}
      />
      <UpdateDialog
        open={dialog.open}
        pressed={dialog.version}
        notStarted={dialog.notStarted}
        from={releases.data?.running ?? ""}
        checking={releases.data?.checking ?? false}
        onClose={() => setDialog((last) => ({ ...last, open: false }))}
        returnFocus={() => (updateButton.current ?? heading.current)?.focus()}
      />
      <span role="status" aria-live="polite" className="sr-only">
        {check.announcement}
      </span>
    </section>
  );
}
