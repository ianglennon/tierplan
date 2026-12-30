// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { Link } from "@tanstack/react-router";
import { TriangleAlert } from "lucide-react";
import { type ReactNode, useId } from "react";

import type { InstallInfo } from "@/api/selfupdate";
import { CopyableCode } from "@/components/copyable-code";
import { rich } from "@/features/https/sentence";
import { linkClass } from "@/features/settings/about-shared";
import { useT } from "@/i18n/use-t";
import { cn } from "@/lib/utils";

declare const __TIERPLAN_SOURCE_URL__: string;

const KEY = "settings.about.install";
const MANUAL = `${KEY}.manual`;
const STEPS = `${KEY}.steps`;
const BACK = `${KEY}.back`;

// The docs the steps point at, on the main branch, which holds the docs of what is released. Each is
// built from the build's own source URL and a fixed path, never from anything the server sends.
const UPGRADE_DOCS = "docs/upgrade.md";
const ROLLING_BACK = "docs/upgrade.md#rolling-back";
const RESTORING = "docs/backup.md#restoring";

type Manual = NonNullable<InstallInfo["manual"]>;
type Step = Manual["steps"][number];

// The step kinds the page has words for. A kind of a newer server is drawn with its command alone.
const KINDS: readonly string[] = [
  "backup",
  "pull",
  "stop",
  "restart_off",
  "rename",
  "run",
  "connect",
  "logs",
  "edit_image",
  "compose_pull",
  "compose_up",
  "stack_deploy",
  "service_update",
  "new_install",
  "restore",
  "image_ref",
];
// Why there is no command, as far as the page has words for it.
const NO_COMMAND: readonly string[] = [
  "up_to_date",
  "none_offered",
  "check_off",
  "not_release",
  "other_source",
  "never_checked",
  "never_succeeded",
  "release_unreadable",
];
// What an older version is put back with, for the shapes that have steps of their own. docker run has
// a list of its own.
const BACK_SHAPES: readonly string[] = ["compose", "swarm_stack", "swarm_service"];

// A link that stands alone, not in a sentence.
export const standalone = cn(linkClass, "inline-flex items-center self-start max-md:min-h-11");

// A link to a page of the docs, in a new tab, which its name says.
export function DocsLink({
  path,
  name,
  className,
}: {
  path: string;
  name: string;
  className: string;
}) {
  const t = useT();
  return (
    <a
      href={`${__TIERPLAN_SOURCE_URL__}/blob/main/${path}`}
      target="_blank"
      rel="noopener noreferrer"
      className={className}
    >
      {t(name)}
      <span className="sr-only"> {t(`${MANUAL}.newTab`)}</span>
    </a>
  );
}

// The names of what the docker run command lacks, under a label. An empty list is not drawn.
function Missing({ label, names }: { label: string; names: readonly string[] }) {
  const id = useId();
  if (names.length === 0) return null;
  return (
    <div className="flex min-w-0 flex-col gap-1">
      <p id={id}>{label}</p>
      <ul aria-labelledby={id} className="flex min-w-0 flex-wrap gap-x-4 gap-y-1">
        {names.map((name) => (
          <li key={name} className="min-w-0 font-mono text-xs break-all">
            {name}
          </li>
        ))}
      </ul>
    </div>
  );
}

const incomplete = (manual: Manual) =>
  manual.missingEnv.length > 0 || manual.missingOptions.length > 0;

// The number of a step as the list shows it, or 0 when there is none.
const numberOf = (steps: readonly Step[], kind: string) =>
  steps.findIndex((step) => step.kind === kind) + 1;

// What stands around the command of one step: its caption, what has to be read before it is run,
// what is said of what happens next, and what its copy button copies.
export interface Words {
  caption?: ReactNode;
  before?: ReactNode;
  after?: ReactNode;
  label: string;
}

// The words are chosen by the step's kind, the shape and the block. The command is the server's and is
// neither built nor changed here (D-13).
function useWords(info: InstallInfo, manual: Manual, steps: readonly Step[]) {
  const t = useT();
  const node = info.node?.name ?? "";
  const dir = manual.dataDir;
  // With an anonymous volume, what would leave the data behind is named beside the step.
  const anonymous = info.capability.reasons.some((r) => r.code === "data_anonymous");
  const swarm = info.shape === "swarm_stack" || info.shape === "swarm_service";

  return (step: Step, number: number): Words => {
    const of = (name: string, options?: Record<string, unknown>) =>
      t(`${STEPS}.${step.kind}.${name}`, options);
    const said = (name: string, values: Record<string, string>) =>
      rich(t, `${STEPS}.${step.kind}.${name}`, values);
    if (!KINDS.includes(step.kind)) return { label: t(`${STEPS}.other.label`, { number }) };

    const words: Words = { caption: of("caption"), label: of("label") };
    switch (step.kind) {
      case "backup":
        words.before = (
          <>
            {swarm && node !== "" ? <p>{said("runOn", { node })}</p> : null}
            <p>{of("before")}</p>
          </>
        );
        words.after = (
          <>
            <p>{said("after", { dir })}</p>
            <Link to="/settings/backup" className={standalone}>
              {of("link")}
            </Link>
          </>
        );
        break;
      case "stop":
        words.before = <p>{of("before", { run: numberOf(steps, "run") })}</p>;
        break;
      case "restart_off":
        words.after = <p>{of("after", { policy: manual.restartPolicy })}</p>;
        break;
      case "rename":
        words.after = <p>{of("after")}</p>;
        break;
      case "run":
        words.before = incomplete(manual) ? (
          <>
            <p className="font-semibold text-foreground">{of("incomplete")}</p>
            <p>{of("couldNot")}</p>
            <Missing label={of("env")} names={manual.missingEnv} />
            {manual.missingEnv.length > 0 ? (
              <p>{said("replace", { guard: `"\${SET_…}"`, example: "-e NAME='value'" })}</p>
            ) : null}
            <Missing label={of("options")} names={manual.missingOptions} />
          </>
        ) : (
          <p>{of("rebuilt")}</p>
        );
        if (anonymous) words.after = <p>{of("anonymous")}</p>;
        break;
      case "connect":
        words.caption = of("caption", { network: step.network });
        words.label = of("label", { network: step.network });
        break;
      case "logs":
        words.after = (
          <>
            <p>{of("after")}</p>
            {info.shape === "docker_run" ? (
              <p>{of("remove", { oldName: manual.oldName })}</p>
            ) : null}
          </>
        );
        break;
      case "edit_image": {
        const compose = info.shape === "compose";
        words.caption = of(compose ? "composeCaption" : "stackCaption");
        words.before = (
          <>
            <p>{said("before", { service: manual.fileService })}</p>
            {compose && step.files.length > 0 ? (
              <>
                <p>{of("startedFrom")}</p>
                {step.files.map((file) => (
                  <p key={file} className="font-mono text-xs break-all">
                    {file}
                  </p>
                ))}
              </>
            ) : null}
            {compose && step.files.length === 0 ? <p>{of("noFile")}</p> : null}
          </>
        );
        if (compose && anonymous) words.after = <p>{of("anonymous")}</p>;
        break;
      }
      case "compose_up":
      case "stack_deploy":
      case "service_update":
        words.before = <p>{of("before")}</p>;
        break;
      case "new_install":
        words.caption = said("caption", { dir });
        // Swarm replaces a task that is stopped by hand, with an empty volume.
        words.after = <p>{of(swarm ? "afterSwarm" : "after")}</p>;
        break;
      case "restore":
        words.after = (
          <>
            <p>{of("text")}</p>
            <DocsLink path={RESTORING} name={`${STEPS}.restore.link`} className={standalone} />
          </>
        );
        break;
      case "image_ref":
        words.after = (
          <>
            <p>
              {rich(t, `${STEPS}.image_ref.after`, {
                settings: (
                  <Link to="/settings/backup" className={linkClass}>
                    {of("settings")}
                  </Link>
                ),
              })}
            </p>
            <DocsLink path={UPGRADE_DOCS} name={`${STEPS}.image_ref.link`} className={standalone} />
          </>
        );
        break;
      default:
        break;
    }
    return words;
  };
}

export function Notes({ children }: { children: ReactNode }) {
  return (
    <div className="flex min-w-0 flex-col gap-1 wrap-anywhere text-muted-foreground">
      {children}
    </div>
  );
}

// One step of a list: its words around its command. children stand under them, for a step that has
// more than one command.
export function StepItem({
  command,
  words,
  children,
}: {
  command: string;
  words: Words;
  children?: ReactNode;
}) {
  return (
    <li className="min-w-0">
      <div className="flex min-w-0 flex-col gap-2">
        {words.caption ? <p className="font-semibold wrap-anywhere">{words.caption}</p> : null}
        {words.before ? <Notes>{words.before}</Notes> : null}
        {command ? <CopyableCode code={command} label={words.label} /> : null}
        {words.after ? <Notes>{words.after}</Notes> : null}
        {children}
      </div>
    </li>
  );
}

// The line above the steps: where to run them, or why there are none of their own.
function Intro({ info, manual }: { info: InstallInfo; manual: Manual }) {
  const t = useT();
  const line = () => {
    if (manual.block === "image_only") return t(`${MANUAL}.intro.imageOnly`);
    if (manual.block === "fresh_install") return t(`${MANUAL}.intro.fresh`);
    if (info.shape === "swarm_stack" || info.shape === "swarm_service") {
      return info.node
        ? rich(t, `${MANUAL}.intro.swarm`, { node: info.node.name })
        : t(`${MANUAL}.intro.swarmNoNode`);
    }
    const noFile = manual.steps.some((s) => s.kind === "edit_image" && s.files.length === 0);
    return t(`${MANUAL}.intro.${info.shape === "compose" && noFile ? "composeFolder" : "host"}`);
  };
  return <p data-slot="manual-intro">{line()}</p>;
}

// What has to be done to a swarm service before the step that makes its new task: more replicas
// would share one database, and a task that is not pinned can start where the data is not. The
// commands stay as they are (D-11): a volume that every node reaches needs no constraint.
const SWARM_WARNINGS: Record<string, string> = {
  swarm_replicas: "replicas",
  swarm_not_pinned: "notPinned",
  swarm_worker: "worker",
};

// The reasons for which a new container would not have the data. With --rm alone it would (WR-C3).
const LOSES_DATA: readonly string[] = ["data_not_mounted", "data_tmpfs", "data_anonymous"];

// The sentences of the warning box, or none when the steps need no box.
function useWarnings(info: InstallInfo, manual: Manual, steps: readonly Step[]) {
  const t = useT();
  const warn = (name: string, options?: Record<string, unknown>) =>
    t(`${MANUAL}.warning.${name}`, options);
  const has = (code: string) => info.capability.reasons.some((r) => r.code === code);
  if (manual.block === "fresh_install") {
    const rm = has("auto_remove");
    if (rm && !LOSES_DATA.some(has)) return [warn("autoRemoveOnly")];
    return [
      warn("fresh"),
      ...(has("data_tmpfs") ? [warn("tmpfs", { dir: manual.dataDir })] : []),
      ...(rm ? [warn("autoRemove")] : []),
    ];
  }
  const run = numberOf(steps, "run");
  const stop = numberOf(steps, "stop");
  if (run > 0 && stop > 0) return [warn(incomplete(manual) ? "missing" : "check", { run, stop })];
  // Only a swarm shape has a step that makes a new task.
  const step = numberOf(steps, "stack_deploy") || numberOf(steps, "service_update");
  if (step === 0) return [];
  return info.capability.reasons.flatMap((reason) => {
    const name = SWARM_WARNINGS[reason.code];
    return name ? [warn(name, { step, node: reason.node })] : [];
  });
}

// A box of sentences to read before going on. It is no alert, so that it is not announced on load.
export function WarningBox({ lines }: { lines: readonly string[] }) {
  return (
    <div className="flex gap-2 rounded-md border p-4">
      <TriangleAlert
        aria-hidden="true"
        className="mt-0.5 size-4 shrink-0 text-status-warning-text"
      />
      <div className="flex min-w-0 flex-col gap-1 font-semibold wrap-anywhere">
        {lines.map((line) => (
          <p key={line}>{line}</p>
        ))}
      </div>
    </div>
  );
}

// The box before steps that can stop the server or lose data. Only docker run has a run step to
// finish before its stop step (D-44).
function Warning({
  info,
  manual,
  steps,
}: {
  info: InstallInfo;
  manual: Manual;
  steps: readonly Step[];
}) {
  const lines = useWarnings(info, manual, steps);
  if (lines.length === 0) return null;
  return <WarningBox lines={lines} />;
}

// Inline code of a sentence about going back. It is prose with no copy button, so that the commands
// are not pasted as one run: the snapshot has to be restored in between.
function Command({ children }: { children: string }) {
  return <code className="rounded bg-muted px-1 font-mono text-xs wrap-anywhere">{children}</code>;
}

// How to get back to the old version, for the steps that replace the server (D-38). A new container
// keeps the name, and the old one was renamed. TierPlan is stopped first, so that the database is not
// replaced under a running server; a swarm service by scaling it, or swarm starts a new task. The name
// of a container is one that Docker made sure is plain. That of a service is from a label, which can
// hold anything, so its commands come from the server, quoted (T-51-26).
function GoingBack({ info, manual }: { info: InstallInfo; manual: Manual }) {
  const t = useT();
  const dockerRun = info.shape === "docker_run";
  if (manual.block !== "update" || !(dockerRun || BACK_SHAPES.includes(info.shape))) return null;
  const rolling = <DocsLink path={ROLLING_BACK} name={`${BACK}.rolling`} className={linkClass} />;
  const values = {
    name: info.container,
    oldName: manual.oldName,
    policy: manual.restartPolicy,
  };
  const command = (name: string) => <Command>{t(`${BACK}.command.${name}`, values)}</Command>;
  const policy = manual.restartPolicy !== "" && manual.restartPolicy !== "no";
  return (
    <div className="flex min-w-0 flex-col gap-2 wrap-anywhere">
      <h4 className="font-semibold">{t(`${BACK}.heading`)}</h4>
      {dockerRun ? (
        <>
          <p>{t(`${BACK}.older`)}</p>
          <ol className="flex min-w-0 list-decimal flex-col gap-1 pl-5">
            <li>
              {rich(t, `${BACK}.run.stop`, { stop: command("stop"), remove: command("remove") })}
            </li>
            <li>{rich(t, `${BACK}.run.restore`, { link: rolling })}</li>
            <li>{rich(t, `${BACK}.run.rename`, { command: command("rename") })}</li>
            {policy ? (
              <li>{rich(t, `${BACK}.run.policy`, { command: command("policy") })}</li>
            ) : null}
            <li>{rich(t, `${BACK}.run.start`, { command: command("start") })}</li>
          </ol>
        </>
      ) : (
        <p>
          {rich(t, `${BACK}.${info.shape}`, {
            link: rolling,
            stop: command("stop"),
            down: <Command>{manual.scaleDown}</Command>,
            up: <Command>{manual.scaleUp}</Command>,
          })}
        </p>
      )}
    </div>
  );
}

function ManualSteps({ info, manual }: { info: InstallInfo; manual: Manual }) {
  const t = useT();
  // A step with neither words nor a command has nothing to show, and takes no number.
  const steps = manual.steps.filter((s) => KINDS.includes(s.kind) || s.command !== "");
  const words = useWords(info, manual, steps);
  return (
    <div className="flex min-w-0 flex-col gap-4">
      <div className="flex flex-col gap-1">
        <h3 className="font-semibold wrap-anywhere">
          {t(`${MANUAL}.heading`, { version: manual.version })}
        </h3>
        {manual.skipped ? <p className="text-muted-foreground">{t(`${MANUAL}.skipped`)}</p> : null}
      </div>
      <Intro info={info} manual={manual} />
      <Warning info={info} manual={manual} steps={steps} />
      <ol className="flex min-w-0 list-decimal flex-col gap-4 pl-5">
        {steps.map((step, i) => (
          // The key holds no command, so that the focus on a copy button survives a re-read.
          <StepItem
            key={`${step.kind}/${step.network}`}
            command={step.command}
            words={words(step, i + 1)}
          />
        ))}
      </ol>
      <GoingBack info={info} manual={manual} />
    </div>
  );
}

// How to update this install by hand (D-10, D-11), or the one reason why there is no command. It is
// part of the install's answer and has no request of its own. There is no button to update with
// (D-09).
export function InstallSteps({ info }: { info: InstallInfo }) {
  const t = useT();
  if (!info.manual) {
    const code = NO_COMMAND.includes(info.noCommand) ? info.noCommand : "other";
    return <p>{t(`${KEY}.noCommand.${code}`)}</p>;
  }
  return <ManualSteps info={info} manual={info.manual} />;
}
