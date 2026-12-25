// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { Children } from "react";
import Markdown, { type Components } from "react-markdown";
import remarkGfm from "remark-gfm";

import { linkClass } from "@/features/settings/about-shared";
import { useT } from "@/i18n/use-t";
import { cn } from "@/lib/utils";

// The notes of one release, drawn from Markdown (REL-04; D-26, D-42; the UI spec's "Markdown element
// styles"). This is the only file that imports the Markdown packages, and it is loaded only when
// there are notes to show.
//
// The text is written on GitHub and shown to an instance admin, so it is data from outside:
// - raw HTML is skipped, and no plugin that parses it is ever added;
// - an image is not drawn, so nothing is loaded from the text, and neither is a task list's box;
// - only http and https addresses become links. A link whose address is dropped is plain text.
// Each component takes the parts it needs and passes nothing else on to the page.

const KEY = "settings.about.updates.notes";

const WEB_ADDRESS = /^https?:\/\//i;
const webAddressOnly = (url: string) => (WEB_ADDRESS.test(url) ? url : "");

// Code in a cell breaks as the cell's own words do, so that a column is as wide as a name in it:
// the table scrolls rather than the name being broken in two.
const CELL =
  "min-w-32 border-b px-2 py-1 text-left align-top wrap-break-word [&_code]:wrap-break-word";

function Link({ href, children }: { href?: string; children?: React.ReactNode }) {
  const t = useT();
  if (!href) return <>{children}</>;
  // A link around an image alone would be left empty.
  if (Children.count(children) === 0) return null;
  return (
    <a href={href} target="_blank" rel="noopener noreferrer" className={linkClass}>
      {children}
      <span className="sr-only"> {t(`${KEY}.newTab`)}</span>
    </a>
  );
}

// The lines of a code block are kept, so it scrolls sideways by itself and takes the focus, to scroll
// by keyboard.
function CodeBlock({ children }: { children?: React.ReactNode }) {
  const t = useT();
  return (
    // biome-ignore lint/a11y/useSemanticElements: the pre the UI spec names, with a region's name.
    <pre
      // biome-ignore lint/a11y/noNoninteractiveTabindex: a region that scrolls has to take the focus.
      tabIndex={0}
      role="region"
      aria-label={t(`${KEY}.code`)}
      className="mt-2 overflow-x-auto rounded-md bg-muted p-2 text-xs focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none [&>code]:bg-transparent [&>code]:p-0"
    >
      {children}
    </pre>
  );
}

// A wide table scrolls inside its own region, so that the page never does.
function Table({ children }: { children?: React.ReactNode }) {
  const t = useT();
  return (
    // biome-ignore lint/a11y/useSemanticElements: the region the UI spec names, around the table.
    <div
      role="region"
      // biome-ignore lint/a11y/noNoninteractiveTabindex: a region that scrolls has to take the focus.
      tabIndex={0}
      aria-label={t(`${KEY}.table`)}
      className="mt-2 overflow-x-auto rounded-md border focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
    >
      <table className="w-full text-xs">{children}</table>
    </div>
  );
}

const heading = (Tag: "h4" | "h5" | "h6", className: string) =>
  function Heading({ children }: { children?: React.ReactNode }) {
    return <Tag className={cn("font-semibold", className)}>{children}</Tag>;
  };

// The page's own headings go down to h3, the release, so a heading of the notes starts at h4. None
// gets an id: it could take one the page uses.
const H4 = heading("h4", "mt-4 border-b pb-1 text-sm");
const H5 = heading("h5", "mt-4 text-sm");
const H6 = heading("h6", "mt-2 text-xs");

const COMPONENTS: Components = {
  h1: H4,
  h2: H4,
  h3: H5,
  h4: H6,
  h5: H6,
  h6: H6,
  p: ({ children }) => <p className="mt-2">{children}</p>,
  ul: ({ children }) => <ul className="mt-2 list-disc pl-5">{children}</ul>,
  ol: ({ children, start }) => (
    <ol start={start} className="mt-2 list-decimal pl-5">
      {children}
    </ol>
  ),
  li: ({ children }) => <li className="mt-1">{children}</li>,
  a: ({ href, children }) => <Link href={href}>{children}</Link>,
  code: ({ children }) => (
    <code className="rounded bg-muted px-1 font-mono text-xs wrap-anywhere">{children}</code>
  ),
  pre: ({ children }) => <CodeBlock>{children}</CodeBlock>,
  blockquote: ({ children }) => (
    <blockquote className="mt-2 border-l-2 pl-3 text-muted-foreground">{children}</blockquote>
  ),
  hr: () => <hr className="my-4" />,
  table: ({ children }) => <Table>{children}</Table>,
  thead: ({ children }) => <thead className="bg-muted font-semibold">{children}</thead>,
  th: ({ children }) => (
    <th scope="col" className={CELL}>
      {children}
    </th>
  ),
  td: ({ children }) => <td className={CELL}>{children}</td>,
  strong: ({ children }) => <strong className="font-semibold">{children}</strong>,
  em: ({ children }) => <em className="italic">{children}</em>,
  del: ({ children }) => <del className="line-through">{children}</del>,
};

export function ReleaseNotesMarkdown({ text }: { text: string }) {
  return (
    <div className="min-w-0 wrap-anywhere text-sm [&>*:first-child]:mt-0">
      <Markdown
        remarkPlugins={[remarkGfm]}
        skipHtml
        disallowedElements={["img", "input"]}
        urlTransform={webAddressOnly}
        components={COMPONENTS}
      >
        {text}
      </Markdown>
    </div>
  );
}
