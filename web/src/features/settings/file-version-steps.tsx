// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import type { InstallInfo } from "@/api/selfupdate";
import { CopyableCode } from "@/components/copyable-code";
import { rich } from "@/features/https/sentence";
import { DocsLink, StepItem, standalone, type Words } from "@/features/settings/install-steps";
import { useT } from "@/i18n/use-t";

const KEY = "settings.about.fileImage";
// The heading of the upgrade guide about such a file, on the main branch.
const GUIDE = "docs/upgrade.md#when-your-file-names-an-older-version";

// The sentence for why the server gives no command, where the data is the reason.
const WITHHELD: Record<string, string> = {
  data_lost: "withheldDataLost",
  data_unknown: "withheldDataUnknown",
};

type FileImage = NonNullable<InstallInfo["fileImage"]>;
type Step = FileImage["steps"][number];

// The words of one command, chosen by its kind. A kind of a newer server is drawn with its command
// under a general caption.
function useStepWords() {
  const t = useT();
  return (step: Step, number: number): Words => {
    const of = (kind: string, name: string) => t(`${KEY}.step.${kind}.${name}`, { number });
    switch (step.kind) {
      case "compose_pull":
        return { caption: of(step.kind, "caption"), label: of(step.kind, "label") };
      case "compose_up":
        return {
          caption: of(step.kind, "caption"),
          before: <p>{of(step.kind, "restarts")}</p>,
          label: of(step.kind, "label"),
        };
      case "stack_deploy":
        return {
          caption: of(step.kind, "caption"),
          before: <p>{`${of(step.kind, "replace")} ${of(step.kind, "stopFirst")}`}</p>,
          label: of(step.kind, "label"),
        };
      default:
        return { caption: of("other", "caption"), label: of("other", "label") };
    }
  };
}

// How to correct the file and apply it (D-31, D-54): the line to write, the commands, what that does
// to TierPlan and where the guide says more. Every line and command is the server's, drawn as it
// came: the page builds none and joins nothing to one. Where the server withholds the commands for the
// sake of the data, the page says so and promises no restart: applying the file could lose the data.
export function FileVersionSteps({ file, kind }: { file: FileImage; kind: "compose" | "stack" }) {
  const t = useT();
  const words = useStepWords();
  const { running, minor } = file;
  // Without a known digest the exact line names no more than a tag, so it is left out.
  const exact = file.exactLine.includes("@") ? file.exactLine : "";
  const commands = file.steps.filter((step) => step.command !== "");
  const restarts = t(`${KEY}.restartsOnce`, { minor, running });
  const withheld = WITHHELD[file.withheld];
  const noCommands = withheld ? `${KEY}.${kind}.${withheld}` : `${KEY}.noCommands`;
  return (
    <div data-slot="file-steps" className="flex min-w-0 flex-col gap-4">
      <h3 className="font-semibold">{t(`${KEY}.stepsHeading`)}</h3>
      {commands.length > 0 ? <p>{t(`${KEY}.${kind}.intro`)}</p> : null}
      <ol className="flex min-w-0 list-decimal flex-col gap-4 pl-5">
        <StepItem
          command={file.proposedLine}
          words={{
            caption: t(`${KEY}.${kind}.imageCaption`),
            before: <p>{rich(t, `${KEY}.changeOnly`, { service: file.service })}</p>,
            after: <p>{t(`${KEY}.variable`)}</p>,
            label: t(`${KEY}.proposedLabel`),
          }}
        >
          {exact ? (
            <>
              <p className="wrap-anywhere">{t(`${KEY}.orExact`, { running })}</p>
              <CopyableCode code={exact} label={t(`${KEY}.exactLabel`)} />
            </>
          ) : null}
        </StepItem>
        {commands.map((step, i) => (
          // The key holds no command, so that the focus on a copy button survives a re-read.
          <StepItem key={step.kind} command={step.command} words={words(step, i + 2)} />
        ))}
      </ol>
      {commands.length === 0 ? <p>{t(noCommands)}</p> : null}
      {withheld ? null : (
        <p className="wrap-anywhere">
          {exact ? `${restarts} ${t(`${KEY}.${kind}.exactToo`, { running })}` : restarts}
        </p>
      )}
      <p>{`${t(`${KEY}.warningGoes`)} ${t(`${KEY}.reload`)}`}</p>
      <DocsLink path={GUIDE} name={`${KEY}.link`} className={standalone} />
    </div>
  );
}
