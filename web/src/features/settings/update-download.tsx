// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useRef, useState } from "react";

import { readReleasesAgain } from "@/api/releases";
import {
  cancelSelfUpdateDownload,
  downloadJobKey,
  downloadJobQuery,
  downloadSelfUpdate,
  readinessQuery,
  type SelfUpdateInfo,
  selfUpdateQuery,
} from "@/api/selfupdate";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { Progress } from "@/components/ui/progress";
import { Spinner } from "@/components/ui/spinner";
import { downloadKey } from "@/features/settings/update-words";
import { useT } from "@/i18n/use-t";
import { formatBytes } from "@/lib/format";

// The download of the image inside the update dialog (SELF-03; D-07, D-09; the UI spec's stages 6 and
// 8 and its "Download block"). It is started by a press, followed by its job and cancelled. Its end
// reads readiness again and does nothing else: it never starts the update.

const KEY = "settings.about.update.download";

// Buttons are 44px high under 768px.
const TOUCH = "h-11 md:h-8";

// What went wrong with the last request that started or cancelled a download.
interface Problem {
  at: "start" | "cancel";
  // The text of an alert that is not about why a download failed.
  key?: string;
  // Why the download was not started, as a text key.
  why?: string;
}

export function useUpdateDownload({
  state,
  version,
}: {
  state: SelfUpdateInfo | undefined;
  // The version the dialog shows.
  version: string;
}) {
  const client = useQueryClient();
  const named = state?.download ?? null;
  // The job this dialog waits for the end of: one that it saw running, or one that it started.
  const [followed, setFollowed] = useState("");
  const jobId = named?.jobId ?? followed;
  const live = named ? named.state === "running" : followed !== "";
  const job = useQuery({
    ...downloadJobQuery(jobId, live),
    enabled: jobId !== "" && (live || followed !== "" || named?.state === "failed"),
  });
  // The job is read more often than the state, so its end is the news.
  const final = job.data && job.data.state !== "running" ? job.data.state : undefined;
  const current = jobId === "" ? "" : (final ?? named?.state ?? "running");
  const running = current === "running";
  if (running && followed !== jobId) setFollowed(jobId);
  // It ended, and what it changed has not been read yet: the dialog stays as it is until then.
  const settling = !running && followed !== "";

  // Set once that was read, one object for each download that was followed to its end.
  const [end, setEnd] = useState<{ state: string } | null>(null);
  const read = useRef("");
  useEffect(() => {
    if (!settling || read.current === followed) return;
    read.current = followed;
    void Promise.all([
      client.refetchQueries({ queryKey: selfUpdateQuery.queryKey }),
      client.refetchQueries({ queryKey: readinessQuery.queryKey }),
    ]).then(() => {
      setFollowed((last) => (last === followed ? "" : last));
      setEnd({ state: current });
    });
  }, [settling, followed, current, client]);

  const [problem, setProblem] = useState<Problem | null>(null);
  // What a request said no longer holds once a download runs, or once it has ended.
  if (problem && (problem.at === "start" ? running : !running)) setProblem(null);

  const sending = useRef(false);
  const [starting, setStarting] = useState(false);
  // Set once this dialog has started a download.
  const [started, setStarted] = useState(false);
  const start = async () => {
    // Set at the press itself, so that a double press sends one request.
    if (sending.current) return;
    sending.current = true;
    setStarting(true);
    const answer = await downloadSelfUpdate();
    sending.current = false;
    setStarting(false);
    setStarted(true);
    if (answer.kind === "started") {
      setProblem(null);
      setEnd(null);
      client.setQueryData(
        selfUpdateQuery.queryKey,
        (last) =>
          last && {
            ...last,
            download: { jobId: answer.jobId, version, state: "running" as const },
          },
      );
      setFollowed(answer.jobId);
    } else {
      setProblem(
        answer.kind === "noAnswer"
          ? { at: "start", key: `${KEY}.noAnswer` }
          : { at: "start", why: downloadKey(answer.type ?? "", answer.status) },
      );
      // The refusal can say that something here has changed. Not when Docker did not answer: a read now
      // would find it away too, and would take the button away.
      if (!(answer.kind === "refused" && answer.type === "install_unreadable")) {
        void client.invalidateQueries({ queryKey: readinessQuery.queryKey });
      }
      if (answer.kind === "refused" && answer.type === "offer_changed") {
        void readReleasesAgain(client);
      }
    }
    // Nothing reads the state again by itself, so nothing would start to follow the download.
    void client.invalidateQueries({ queryKey: selfUpdateQuery.queryKey });
  };

  // The job whose cancel was sent.
  const cancelled = useRef("");
  const [cancelSent, setCancelSent] = useState("");
  const cancel = async () => {
    if (!running || cancelled.current === jobId) return;
    const id = jobId;
    cancelled.current = id;
    setCancelSent(id);
    setProblem(null);
    const answer = await cancelSelfUpdateDownload(id);
    if (answer.kind === "cancelled") {
      // A read that went out before the cancel must not say running after it.
      await client.cancelQueries({ queryKey: downloadJobKey(id) });
      client.setQueryData(downloadJobKey(id), answer.job);
    } else if (
      answer.kind === "refused" &&
      (answer.type === "download_finished" || answer.type === "job_not_found")
    ) {
      void client.invalidateQueries({ queryKey: downloadJobKey(id) });
    } else {
      cancelled.current = "";
      setCancelSent("");
      setProblem({ at: "cancel", key: `${KEY}.cancelUnconfirmed` });
    }
    void client.invalidateQueries({ queryKey: selfUpdateQuery.queryKey });
  };

  const item = job.data?.items?.[0];
  // The job starts with the signature, and a phase the page does not know counts bytes.
  const signature = !item || item.result.phase === "signature";
  const failed = current === "failed" || current === "interrupted" || current === "partial";
  // Why is not said before the job has answered, so that one alert is not followed by another.
  const known = current === "interrupted" || final !== undefined || job.errorUpdateCount > 0;
  const code = item?.code || (current === "interrupted" ? "interrupted" : "");
  const active = running || settling;

  return {
    // A download runs, or has just ended and is being read.
    active,
    settling,
    // The state as the dialog's stage is chosen from it: the job knows more than the state read.
    state: active
      ? ({
          button: "hidden",
          inProgress: null,
          last: null,
          ...state,
          download: { jobId, version, state: "running" },
        } satisfies SelfUpdateInfo)
      : state && { ...state, download: null },
    signature,
    current: item?.current ?? 0,
    total: signature ? 0 : (item?.total ?? 0),
    lost: running && (job.isError || (!job.data && job.errorUpdateCount > 0)),
    // Why the last download of this release failed, as the job's code, or null.
    failure: !active && failed && known ? code : null,
    cancelled: !active && current === "cancelled",
    again: !active && (failed || problem?.at === "start"),
    problem,
    starting,
    started,
    cancelSent: cancelSent !== "" && cancelSent === jobId,
    end,
    start,
    cancel,
    // A person asked again: what a request said is old.
    forget: () => setProblem(null),
  };
}

type Download = ReturnType<typeof useUpdateDownload>;

function Failed({ children }: { children: string }) {
  return (
    <Alert variant="destructive">
      <AlertDescription>{children}</AlertDescription>
    </Alert>
  );
}

// The block of the two stages: what runs and how far it is, or what a press would do and how the last
// one ended. The bytes are not announced.
export function UpdateDownload({
  download,
  running,
  version,
}: {
  download: Download;
  // Stage 6, else stage 8.
  running: boolean;
  version: string;
}) {
  const t = useT();
  const block = useRef<HTMLDivElement>(null);
  const { problem, started, end, failure, current, total } = download;
  // The block is the last thing of a long body. What a press here leads to is brought into view; a
  // dialog that was only opened stays at its top.
  // A line that comes later makes the block higher: the count, the lost line or an alert.
  const lines = [running, total > 0, download.lost, failure, problem?.key ?? problem?.why];
  const shown = started || end !== null ? lines.join(" ") : "";
  useEffect(() => {
    if (shown) block.current?.scrollIntoView({ block: "nearest" });
  }, [shown]);

  const why = (key: string) => t(`${KEY}.failed`, { version, why: t(key) });
  let body = null;
  if (running) {
    body = (
      <>
        <p>{download.signature ? t(`${KEY}.signature`) : t(`${KEY}.downloading`, { version })}</p>
        <Progress
          aria-label={t(`${KEY}.barLabel`, { version })}
          value={total > 0 ? Math.min(100, (current / total) * 100) : null}
        />
        {total > 0 ? (
          <p className="text-xs text-muted-foreground">
            {t(`${KEY}.count`, { current: formatBytes(current), total: formatBytes(total) })}
          </p>
        ) : null}
        {download.lost ? <p className="text-muted-foreground">{t(`${KEY}.lost`)}</p> : null}
        {problem?.key ? <Failed>{t(problem.key)}</Failed> : null}
      </>
    );
  } else {
    let alert: string | null = null;
    if (problem?.key) alert = t(problem.key, { version });
    else if (problem?.why) alert = why(problem.why);
    else if (failure !== null) alert = why(downloadKey(failure));
    body = (
      <>
        <p>{t(`${KEY}.needed`)}</p>
        {download.cancelled && !problem ? (
          <p className="text-muted-foreground">{t(`${KEY}.cancelled`)}</p>
        ) : null}
        {alert ? <Failed>{alert}</Failed> : null}
      </>
    );
  }
  return (
    <div ref={block} data-slot="update-download" className="flex flex-col gap-2">
      {body}
    </div>
  );
}

// The footer's main button of the two stages. They are two buttons, so that a press that cancels does
// not leave the focus on the one that downloads.
export function DownloadButton({
  download,
  running,
  version,
}: {
  download: Download;
  running: boolean;
  version: string;
}) {
  const t = useT();
  if (running) {
    return (
      <Button
        key="cancel"
        type="button"
        variant="outline"
        className={TOUCH}
        aria-disabled={download.cancelSent || download.settling || undefined}
        onClick={() => void download.cancel()}
      >
        {t(`${KEY}.cancel`)}
      </Button>
    );
  }
  return (
    <Button
      key="download"
      type="button"
      // Its label names the version, which may be long: it wraps inside the button.
      className="h-auto min-h-11 max-w-full shrink py-1 whitespace-normal wrap-anywhere md:min-h-8"
      aria-disabled={download.starting || undefined}
      onClick={() => void download.start()}
    >
      {download.starting ? <Spinner aria-hidden="true" /> : null}
      {download.again ? t(`${KEY}.again`) : t(`${KEY}.button`, { version })}
    </Button>
  );
}
