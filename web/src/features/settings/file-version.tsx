// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery } from "@tanstack/react-query";
import { useRouter } from "@tanstack/react-router";
import { type RefObject, useEffect, useMemo, useRef } from "react";

import { type InstallInfo, installQuery } from "@/api/selfupdate";
import { rich } from "@/features/https/sentence";
import { FileVersionSteps } from "@/features/settings/file-version-steps";
import { WarningBox } from "@/features/settings/install-steps";
import { useArrival } from "@/features/settings/use-arrival";
import { useFocusKeeper } from "@/features/settings/use-focus-keeper";
import { useT } from "@/i18n/use-t";
import { cn } from "@/lib/utils";

const KEY = "settings.about.fileImage";
// The section's id, which the bell's link names in the address.
const ANCHOR = "file-version";

type FileImage = NonNullable<InstallInfo["fileImage"]>;
// Which file the sentences are about. Each has its own, so that no noun is put into one.
type Kind = "compose" | "stack";

const isKind = (kind: string): kind is Kind => kind === "compose" || kind === "stack";

// The states in which the file has to be corrected.
type Drift = "older" | "other_image";

const isDrift = (state: string): state is Drift => state === "older" || state === "other_image";

// The one paragraph of a file with nothing to correct. A state the page has no words for is one that
// cannot be compared.
function Quiet({ file, kind }: { file: FileImage; kind: Kind }) {
  const t = useT();
  const own = `${KEY}.${kind}`;
  const { state, image } = file;
  if (state === "unreadable") {
    // Only a stack is read on a manager alone. Any other reason is an engine that did not answer.
    return (
      <p className="wrap-anywhere">
        {file.reason === "worker" && kind === "stack"
          ? `${t(`${own}.worker`)} ${t(`${own}.workerCheck`)}`
          : `${t(`${own}.notRead`)} ${t(`${KEY}.checkAgain`)}`}
      </p>
    );
  }
  const words = () => {
    if (state === "newer") return rich(t, `${own}.newer`, { image });
    if (state === "matches") {
      return (
        <>
          {rich(t, `${own}.named`, { image })} {t(`${KEY}.matches`)}
        </>
      );
    }
    if (image === "") return t(`${own}.noImage`);
    return (
      <>
        {rich(t, `${own}.named`, { image })} {t(`${KEY}.cannotCompare`)}
      </>
    );
  };
  return <p className="wrap-anywhere text-muted-foreground">{words()}</p>;
}

const MONO = "min-w-0 font-mono text-xs break-all";

// What was applied, what runs and, for compose, the files it was started from.
function Facts({ file, kind }: { file: FileImage; kind: Kind }) {
  const t = useT();
  const paths = kind === "compose" ? file.paths : [];
  return (
    <>
      <dl className="grid max-w-xl grid-cols-[8rem_1fr] gap-x-4 gap-y-2">
        <dt className="text-muted-foreground">{t(`${KEY}.fact.image`)}</dt>
        <dd className={MONO}>{file.image}</dd>
        <dt className="text-muted-foreground">{t(`${KEY}.fact.running`)}</dt>
        <dd className="min-w-0 wrap-anywhere">{file.running}</dd>
        {paths.length > 0 ? (
          <>
            <dt className="text-muted-foreground">{t(`${KEY}.fact.startedFrom`)}</dt>
            {paths.map((path) => (
              <dd key={path} className={cn(MONO, "col-start-2")}>
                {path}
              </dd>
            ))}
          </>
        ) : null}
      </dl>
      {kind === "compose" && paths.length === 0 ? <p>{t(`${KEY}.noFile`)}</p> : null}
    </>
  );
}

// Why the file is a danger, the facts of it and how to correct it.
function Drifted({ file, kind, state }: { file: FileImage; kind: Kind; state: Drift }) {
  const t = useT();
  const own = `${KEY}.${kind}`;
  // The server gives the version the file named without its v.
  const named = `v${file.named}`;
  const lines =
    state === "older"
      ? [
          `${t(`${own}.older`, { named })} ${t(`${KEY}.runs`, { running: file.running })}`,
          `${t(`${own}.olderRisk`, { named })} ${t(`${KEY}.newerDatabase`)}`,
        ]
      : [t(`${own}.otherImage`), `${t(`${own}.otherImageRisk`)} ${t(`${KEY}.ifOlder`)}`];
  return (
    <>
      <WarningBox lines={lines} />
      <Facts file={file} kind={kind} />
      <FileVersionSteps file={file} kind={kind} />
    </>
  );
}

// The section is not there on first paint, so an address that names it is answered when the section
// first appears.
function useArrivalOnAppearing(
  shown: boolean,
  section: RefObject<HTMLElement | null>,
  heading: RefObject<HTMLHeadingElement | null>,
) {
  const router = useRouter({ warn: false });
  const appeared = useRef(false);
  useEffect(() => {
    if (!shown || appeared.current) return;
    appeared.current = true;
    if (router?.state.location.hash !== ANCHOR) return;
    section.current?.scrollIntoView({ block: "start" });
    heading.current?.focus({ preventScroll: true });
  }, [shown, router, section, heading]);
}

// "Your compose file" or "Your stack file" of Settings > About (SELF-07; D-31, D-32, D-54): what the
// file named when it was last applied, as the server compared it with what runs. It comes with the
// read of the install and has none of its own. An install without such a file has no section, and
// while that read is out or has failed there is none either: the install section says so. The page
// compares no versions and nothing here hides a warning.
export function FileVersion() {
  const t = useT();
  const section = useRef<HTMLElement>(null);
  const heading = useRef<HTMLHeadingElement>(null);
  useArrival(ANCHOR, installQuery.queryKey, section, heading);
  const install = useQuery(installQuery);
  const file = install.isError ? null : (install.data?.fileImage ?? null);
  const kind = file && isKind(file.kind) ? file.kind : null;
  useArrivalOnAppearing(kind !== null, section, heading);
  // What a read takes away hands its focus to this heading and, with the whole section gone, to that
  // of the install section, which is always there.
  const fallback = useMemo<RefObject<HTMLHeadingElement | null>>(
    () => ({
      get current() {
        return heading.current ?? document.querySelector<HTMLHeadingElement>("#install-heading");
      },
    }),
    [],
  );
  const focusKeeper = useFocusKeeper(fallback);
  if (!file || !kind) return null;
  return (
    <section
      ref={section}
      id={ANCHOR}
      aria-labelledby="file-version-heading"
      className="flex min-w-0 scroll-mt-4 flex-col gap-4 text-sm"
      {...focusKeeper}
    >
      <div className="flex flex-col gap-1">
        <h2
          ref={heading}
          id="file-version-heading"
          tabIndex={-1}
          className="rounded-sm text-base font-semibold focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
        >
          {t(`${KEY}.${kind}.heading`)}
        </h2>
        <p className="text-xs text-muted-foreground">{t(`${KEY}.description`)}</p>
      </div>
      {isDrift(file.state) ? (
        <Drifted file={file} kind={kind} state={file.state} />
      ) : (
        <Quiet file={file} kind={kind} />
      )}
    </section>
  );
}
