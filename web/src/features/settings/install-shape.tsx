// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { type UseQueryResult, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  type FocusEvent,
  Fragment,
  type ReactNode,
  type RefObject,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
} from "react";

import { type InstallInfo, installQuery, SELF_UPDATE_KEY } from "@/api/selfupdate";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { Separator } from "@/components/ui/separator";
import { Skeleton } from "@/components/ui/skeleton";
import { Spinner } from "@/components/ui/spinner";
import { rich } from "@/features/https/sentence";
import { InstallCapability } from "@/features/settings/install-capability";
import { InstallSteps } from "@/features/settings/install-steps";
import { useT } from "@/i18n/use-t";
import { cn } from "@/lib/utils";

const KEY = "settings.about.install";

type FactName = "stack" | "project" | "service" | "container" | "node" | "projectDir" | "image";

// The fact rows of each shape the server can recognise, in the order they are shown.
const FACTS = {
  swarm_stack: ["stack", "service", "node", "image"],
  swarm_service: ["service", "node", "image"],
  compose: ["project", "service", "projectDir", "image"],
  docker_run: ["container", "image"],
} as const satisfies Record<string, readonly FactName[]>;

type KnownShape = keyof typeof FACTS;
type Shape = KnownShape | "unmanaged" | "unreadable";

// The reasons the page has words for.
const REASONS: readonly string[] = [
  "not_in_container",
  "no_socket",
  "container_unknown",
  "engine_unreachable",
  "socket_refused",
];

function isKnown(shape: Shape): shape is KnownShape {
  return Object.hasOwn(FACTS, shape);
}

// A shape a newer server sends, which this page has no words for, is one that could not be read: it
// is never called unmanaged, and its code is never shown (D-03).
function shapeOf(info: InstallInfo): Shape {
  const code = info.shape as Shape;
  return code === "unmanaged" || isKnown(code) ? code : "unreadable";
}

// Why there is no shape, as a key. An unknown shape gets the general reason, whatever came with it.
function reasonKey(info: InstallInfo): string {
  const worded = shapeOf(info) === info.shape && REASONS.includes(info.reason);
  return `${KEY}.reason.${worded ? info.reason : "other"}`;
}

// What the answer says of one fact, or null when it says nothing: its row is then left out.
function factValue(t: ReturnType<typeof useT>, name: FactName, info: InstallInfo): ReactNode {
  if (name === "node") {
    if (!info.node) return null;
    const { name: node, role } = info.node;
    if (role !== "manager" && role !== "worker") return node;
    return rich(t, `${KEY}.node.${role}`, { node: <span>{node}</span> });
  }
  return info[name] || null;
}

// An image reference and a folder are drawn in mono and break anywhere; a name wraps as words do.
// Nothing is cut short.
const MONO: readonly FactName[] = ["image", "projectDir"];
const MONO_VALUE = "font-mono text-xs break-all";

function Facts({ info, shape }: { info: InstallInfo; shape: KnownShape }) {
  const t = useT();
  return (
    <dl className="grid max-w-xl grid-cols-[8rem_1fr] gap-x-4 gap-y-2">
      {FACTS[shape].map((name) => {
        const value = factValue(t, name, info);
        if (value === null) return null;
        return (
          <Fragment key={name}>
            <dt className="text-muted-foreground">{t(`${KEY}.facts.${name}`)}</dt>
            <dd className={cn("min-w-0", MONO.includes(name) ? MONO_VALUE : "wrap-anywhere")}>
              {value}
            </dd>
          </Fragment>
        );
      })}
    </dl>
  );
}

// What the Try again button of the section needs from it.
interface Retry {
  reading: boolean;
  press: () => void;
}

// It keeps the focus while a read is out: aria-disabled, not disabled. That is why the alert below is
// not the one the other sections of About share. While it reads, its name is the words on it.
function TryAgain({ reading, press }: Retry) {
  const t = useT();
  return (
    <Button
      type="button"
      variant="outline"
      className="h-11 md:h-8"
      aria-label={reading ? undefined : t(`${KEY}.retryAria`)}
      aria-disabled={reading || undefined}
      onClick={press}
    >
      {reading ? <Spinner aria-hidden="true" /> : null}
      {t(reading ? `${KEY}.reading` : `${KEY}.retry`)}
    </Button>
  );
}

// The answer, drawn: the shape in words, then why there is none, or its facts, then whether one click
// is possible, and last how to update by hand. A shape that could not be read can be tried again: the
// others are what the server found. A section has one Try again, so a verdict that can't tell brings
// its own only where the shape was read.
function Answer({ info, retry }: { info: InstallInfo; retry: Retry }) {
  const t = useT();
  const shape = shapeOf(info);
  return (
    <>
      <div className="flex flex-col gap-1">
        <p className="font-semibold">{t(`${KEY}.shape.${shape}`)}</p>
        {isKnown(shape) ? null : (
          <p className="wrap-anywhere text-muted-foreground">
            {rich(t, reasonKey(info), { path: info.socketPath })}
          </p>
        )}
      </div>
      {shape === "unreadable" ? (
        <div>
          <TryAgain {...retry} />
        </div>
      ) : null}
      {isKnown(shape) ? <Facts info={info} shape={shape} /> : null}
      <InstallCapability
        capability={info.capability}
        unmanaged={info.reason}
        socketPath={info.socketPath}
        retry={shape === "unreadable" ? null : <TryAgain {...retry} />}
      />
      <Separator />
      <InstallSteps info={info} />
    </>
  );
}

function Loading() {
  const t = useT();
  return (
    <div aria-busy="true" className="flex max-w-xl flex-col gap-2">
      <span className="sr-only" role="status">
        {t(`${KEY}.loading`)}
      </span>
      <Skeleton className="h-5 w-2/3" />
      <Skeleton className="h-5 w-1/2" />
      <Skeleton className="h-24 w-full" />
    </div>
  );
}

// The alert takes the place of the content as long as the last read failed, so that an old shape
// never stands beside an error. While a read after a failure is out with nothing to show, the query
// says that it is pending again: the alert stays, and its button with it.
function Body({ install, retry }: { install: UseQueryResult<InstallInfo>; retry: Retry }) {
  const t = useT();
  if (install.isError || (!install.data && install.errorUpdateCount > 0)) {
    return (
      <Alert variant="destructive">
        <AlertDescription className="flex flex-wrap items-center gap-3">
          <span>{t(`${KEY}.loadFailed`)}</span>
          <TryAgain {...retry} />
        </AlertDescription>
      </Alert>
    );
  }
  return install.data ? <Answer info={install.data} retry={retry} /> : <Loading />;
}

// What Try again does, and what a screen reader is told of it: once at the press and once when the
// answer is there. A read nobody pressed for is silent, and a failed one is left to the alert, which
// announces itself. Try again reads everything the server says about its own update.
function useTryAgain(install: UseQueryResult<InstallInfo>) {
  const t = useT();
  const client = useQueryClient();
  const [announcement, setAnnouncement] = useState("");
  // Set at the press itself: what the query says of a read reaches the button one render later, and a
  // double click must send one request.
  const sending = useRef(false);
  // Set while the person waits for the answer to a press.
  const awaited = useRef(false);

  useEffect(() => {
    if (install.fetchStatus !== "idle") return;
    if (install.isError) setAnnouncement("");
    else if (awaited.current && install.data) {
      const sentence = t(`${KEY}.shape.${shapeOf(install.data)}`);
      setAnnouncement(t(`${KEY}.announce.read`, { sentence }));
    }
    awaited.current = false;
  });

  const press = () => {
    if (sending.current || install.isFetching) return;
    sending.current = true;
    awaited.current = true;
    setAnnouncement(t(`${KEY}.announce.reading`));
    void client.refetchQueries({ queryKey: SELF_UPDATE_KEY }).finally(() => {
      sending.current = false;
    });
  };
  return { announcement, press };
}

// Keeps the focus from falling to the page when a new answer takes away the element of the section
// that has it: a copy button, a code block, a link or Try again. The heading gets it then. The section
// hands the two handlers its focus events.
function useFocusKeeper(heading: RefObject<HTMLHeadingElement | null>) {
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

// The "How TierPlan was installed" section of Settings > About (SELF-01, D-24). It is read from the
// server's own container and changes nothing. The heading and the description depend on no request,
// and its read is its own: a failure of it or of the release check hides nothing of the other (D-26).
export function InstallShape() {
  const t = useT();
  const install = useQuery(installQuery);
  const heading = useRef<HTMLHeadingElement>(null);
  const { announcement, press } = useTryAgain(install);
  const focusKeeper = useFocusKeeper(heading);
  return (
    <section
      id="install"
      aria-labelledby="install-heading"
      className="flex min-w-0 scroll-mt-4 flex-col gap-4 text-sm"
      {...focusKeeper}
    >
      <div className="flex flex-col gap-1">
        <h2
          ref={heading}
          id="install-heading"
          tabIndex={-1}
          className="rounded-sm text-base font-semibold focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
        >
          {t(`${KEY}.heading`)}
        </h2>
        <p className="text-xs text-muted-foreground">{t(`${KEY}.description`)}</p>
      </div>
      <Body install={install} retry={{ reading: install.isFetching, press }} />
      <span role="status" aria-live="polite" className="sr-only">
        {announcement}
      </span>
    </section>
  );
}
