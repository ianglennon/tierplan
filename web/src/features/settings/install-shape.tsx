// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery } from "@tanstack/react-query";
import { Fragment, type ReactNode } from "react";

import { type InstallInfo, installQuery } from "@/api/selfupdate";
import { Skeleton } from "@/components/ui/skeleton";
import { rich } from "@/features/https/sentence";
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

// The answer, drawn: the shape in words, then why there is none, or its facts.
function Answer({ info }: { info: InstallInfo }) {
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
      {isKnown(shape) ? <Facts info={info} shape={shape} /> : null}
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

// The "How TierPlan was installed" section of Settings > About (SELF-01, D-24). It is read from the
// server's own container and changes nothing. The heading and the description depend on no request.
export function InstallShape() {
  const t = useT();
  const install = useQuery(installQuery);
  return (
    <section
      id="install"
      aria-labelledby="install-heading"
      className="flex min-w-0 scroll-mt-4 flex-col gap-4 text-sm"
    >
      <div className="flex flex-col gap-1">
        <h2
          id="install-heading"
          tabIndex={-1}
          className="rounded-sm text-base font-semibold focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
        >
          {t(`${KEY}.heading`)}
        </h2>
        <p className="text-xs text-muted-foreground">{t(`${KEY}.description`)}</p>
      </div>
      {install.data ? <Answer info={install.data} /> : <Loading />}
    </section>
  );
}
