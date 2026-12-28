// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { ReleaseNotes } from "@/features/settings/release-notes";
import "@/i18n";
import { settled } from "@/test-settle";

// The release notes of Settings > About (REL-04; D-27, D-28, D-44; the UI spec's "Release notes").

const MARKDOWN = "@/features/settings/release-notes-markdown";
const SOURCE = "https://github.com/ianglennon/tierplan";

interface Note {
  version: string;
  body: string;
  truncated: boolean;
  missing: boolean;
}

const note = (version: string, over: Partial<Note> = {}): Note => ({
  version,
  body: `Words of ${version}.`,
  truncated: false,
  missing: false,
  ...over,
});

const list = (releases: Note[], olderOmitted = false) => ({ releases, olderOmitted });
// Newest first, as the server sends them.
const THREE = [note("v0.5.0"), note("v0.4.1"), note("v0.4.0")];
const versions = (count: number) => Array.from({ length: count }, (_, i) => note(`v0.${20 - i}.0`));

let client: QueryClient;
let answer: () => Response | Promise<Response>;
let requests: string[];

const serve = (body: unknown, status = 200) => {
  answer = () => Response.json(body, { status });
};

beforeEach(() => {
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  requests = [];
  serve(list(THREE));
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      requests.push(`${req.method} ${new URL(req.url).pathname}`);
      return answer();
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.doUnmock(MARKDOWN);
  vi.resetModules();
  vi.unstubAllGlobals();
  client.clear();
});

const draw = (Notes: typeof ReleaseNotes = ReleaseNotes, checking = false) =>
  render(
    <QueryClientProvider client={client}>
      <Notes offer="v0.5.0" checking={checking} />
    </QueryClientProvider>,
  );

// The component with a Markdown chunk of the test's own: lazy() keeps what it first loaded, so the
// component has to be loaded anew with it.
const withChunk = async (chunk: () => Promise<never>) => {
  vi.resetModules();
  vi.doMock(MARKDOWN, chunk);
  return (await import("@/features/settings/release-notes")).ReleaseNotes;
};

const headings = () => screen.queryAllByRole("heading", { level: 3 }).map((h) => h.textContent);
const trigger = (version: string) =>
  screen.getByRole("button", { name: `Release notes for ${version}` });
const region = (version: string) =>
  screen.getByRole("region", { name: `Release notes for ${version}` });
const github = (version: string) =>
  screen.getByRole("link", {
    name: `View on GitHub: release ${version} (opens in a new tab)`,
  });
const loaded = async () => {
  await screen.findByText("Words of v0.5.0.");
};

describe("the list of releases", () => {
  it("lists them newest first, the newest open and the others closed and not rendered", async () => {
    draw();
    await loaded();
    expect(headings()).toEqual([
      "Release notes for v0.5.0",
      "Release notes for v0.4.1",
      "Release notes for v0.4.0",
    ]);
    expect(THREE.map((r) => trigger(r.version).getAttribute("aria-expanded"))).toEqual([
      "true",
      "false",
      "false",
    ]);
    expect(screen.getAllByRole("region")).toHaveLength(1);
    expect(screen.queryByText("Words of v0.4.1.")).toBeNull();
    expect(requests).toEqual(["GET /api/settings/releases/notes"]);
  });

  it("opens one without closing another, and closes it again", async () => {
    draw();
    await loaded();
    fireEvent.click(trigger("v0.4.1"));
    expect(await screen.findByText("Words of v0.4.1.")).toBeTruthy();
    expect(screen.getByText("Words of v0.5.0.")).toBeTruthy();
    fireEvent.click(trigger("v0.4.1"));
    await waitFor(() => expect(screen.queryByText("Words of v0.4.1.")).toBeNull());
    expect(screen.getByText("Words of v0.5.0.")).toBeTruthy();
  });

  it("links each release to its page, built from the source and the version alone", async () => {
    serve(list([note("v0.5.0", { body: "[GitHub](https://evil.example/releases)" })]));
    draw();
    const link = await screen.findByRole("link", { name: /View on GitHub/ });
    expect(link).toBe(github("v0.5.0"));
    expect(link.textContent).toBe("View on GitHub");
    expect(link.getAttribute("href")).toBe(`${SOURCE}/releases/tag/v0.5.0`);
    expect(link.getAttribute("target")).toBe("_blank");
    expect(link.getAttribute("rel")).toBe("noopener noreferrer");
    // Outside the heading, so that the heading says only which release it is.
    expect(link.closest("h3")).toBeNull();
  });

  it("puts the notes in a named region of 384px that scrolls and takes a visible focus", async () => {
    draw();
    await loaded();
    const notes = region("v0.5.0");
    expect(notes.getAttribute("tabindex")).toBe("0");
    expect(notes.className.split(" ")).toEqual(
      expect.arrayContaining([
        "max-h-96",
        "min-w-0",
        "overflow-y-auto",
        "rounded-md",
        "border",
        "p-4",
        "focus-visible:ring-2",
        "focus-visible:ring-ring",
      ]),
    );
    notes.focus();
    expect(document.activeElement).toBe(notes);
  });

  it("says nothing at all when there is no release to list", async () => {
    serve(list([]));
    const view = draw();
    await waitFor(() => expect(requests).toHaveLength(1));
    await settled(client);
    await waitFor(() => expect(view.container.innerHTML).toBe(""));
  });

  it.each([
    [1, false],
    [10, false],
    [10, true],
  ])("lists %i releases, older ones left out: %s", async (count, omitted) => {
    serve(list(versions(count), omitted));
    draw();
    await screen.findByText("Words of v0.20.0.");
    expect(headings()).toHaveLength(count);
    const line = screen.queryByText(`Only the newest ${count} releases are shown.`, {
      exact: false,
    });
    const link = screen.queryByRole("link", {
      name: "All releases on GitHub (opens in a new tab)",
    });
    expect(line === null).toBe(!omitted);
    expect(link === null).toBe(!omitted);
    if (link) {
      expect(link.textContent).toBe("All releases on GitHub");
      expect(link.getAttribute("href")).toBe(`${SOURCE}/releases`);
      expect(link.getAttribute("rel")).toBe("noopener noreferrer");
    }
  });
});

describe("the states of the release notes", () => {
  it("shows two skeleton lines and says it is loading before the list is there", () => {
    answer = () => new Promise<Response>(() => {});
    const view = draw();
    expect(screen.getByRole("status").textContent).toBe("Loading release notes…");
    expect(view.container.querySelectorAll('[data-slot="skeleton"]')).toHaveLength(2);
    expect(headings()).toEqual([]);
  });

  it("shows the releases while the code that draws their notes is still loading", async () => {
    draw(await withChunk(() => new Promise<never>(() => {})));
    await waitFor(() => expect(headings()).toHaveLength(3));
    expect(within(region("v0.5.0")).getByRole("status").textContent).toBe("Loading release notes…");
    expect(github("v0.5.0")).toBeTruthy();
  });

  it("says the notes could not be read, and reads them again on Try again", async () => {
    serve({}, 500);
    draw();
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toContain("Couldn't load the release notes.");
    expect(headings()).toEqual([]);
    serve(list(THREE));
    fireEvent.click(within(alert).getByRole("button", { name: "Try again" }));
    await loaded();
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("offers to reload the page when the code of the notes cannot be loaded", async () => {
    const reload = vi.fn();
    vi.stubGlobal("location", {
      href: window.location.href,
      origin: window.location.origin,
      reload,
    });
    // React and the boundary report what they caught.
    const quiet = vi.spyOn(console, "error").mockImplementation(() => {});
    const warned = vi.spyOn(console, "warn").mockImplementation(() => {});
    try {
      draw(
        await withChunk(() =>
          Promise.reject(new TypeError("Failed to fetch dynamically imported module")),
        ),
      );
      const alert = await screen.findByRole("alert");
      expect(alert.textContent).toContain("Couldn't show the release notes.");
      // The releases and their links stay.
      expect(headings()).toHaveLength(3);
      expect(github("v0.5.0")).toBeTruthy();
      fireEvent.click(within(alert).getByRole("button", { name: "Reload page" }));
      expect(reload).toHaveBeenCalledTimes(1);
    } finally {
      quiet.mockRestore();
      warned.mockRestore();
    }
  });

  it("says one release's notes are missing, keeps its link and draws the others", async () => {
    serve(list([note("v0.5.0", { body: "", missing: true }), note("v0.4.0")]));
    draw();
    expect(
      await screen.findByText(
        "TierPlan couldn't get these notes from GitHub. It tries again at a later check.",
      ),
    ).toBeTruthy();
    expect(screen.queryByRole("region")).toBeNull();
    expect(screen.queryByText("This release has no notes.")).toBeNull();
    expect(github("v0.5.0")).toBeTruthy();
    fireEvent.click(trigger("v0.4.0"));
    expect(await screen.findByText("Words of v0.4.0.")).toBeTruthy();
  });

  it("says missing notes are loading while a check runs, and draws those that are there", async () => {
    serve(list([note("v0.5.0", { body: "", missing: true }), note("v0.4.0")]));
    draw(ReleaseNotes, true);
    await waitFor(() => expect(headings()).toHaveLength(2));
    expect(screen.getByRole("status").textContent).toBe("Loading release notes…");
    expect(screen.queryByText(/couldn't get these notes/)).toBeNull();
    fireEvent.click(trigger("v0.4.0"));
    expect(await screen.findByText("Words of v0.4.0.")).toBeTruthy();
  });

  it("says a release has no notes", async () => {
    serve(list([note("v0.5.0", { body: "" })]));
    draw();
    expect(await screen.findByText("This release has no notes.")).toBeTruthy();
    expect(screen.queryByRole("region")).toBeNull();
    expect(github("v0.5.0")).toBeTruthy();
  });

  it("ends notes that were cut with a sentence and the link, inside the region", async () => {
    serve(list([note("v0.5.0", { truncated: true })]));
    draw();
    await loaded();
    const notes = within(region("v0.5.0"));
    const link = notes.getByRole("link", {
      // jsdom joins the two with no space; a browser puts one.
      name: /^Read the full notes on GitHub\. ?\(opens in a new tab\)$/,
    });
    expect(link.getAttribute("href")).toBe(`${SOURCE}/releases/tag/v0.5.0`);
    expect(link.getAttribute("target")).toBe("_blank");
    expect(link.getAttribute("rel")).toBe("noopener noreferrer");
    const sentence = link.closest("p");
    expect(sentence?.textContent).toContain("These notes are too long to show in full. Read the");
    // After the text, as the last thing in the region.
    expect(region("v0.5.0").lastElementChild).toBe(sentence);
    expect(region("v0.5.0").textContent?.indexOf("Words of")).toBe(0);
  });

  it("has no such sentence on notes that are whole", async () => {
    draw();
    await loaded();
    expect(screen.queryByText(/too long to show in full/)).toBeNull();
  });
});

// The update dialog shows the notes inside a block of its own, lower than the section does.
describe("inside the update dialog", () => {
  const block = () => document.querySelector('[data-slot="release-notes"]') as HTMLElement;
  const separators = () => block().querySelectorAll('[data-slot="separator"]').length;
  const heights = () =>
    region("v0.5.0")
      .className.split(" ")
      .filter((name) => name.startsWith("max-h-"));

  it("has a separator and a region of 384px when neither is asked otherwise", async () => {
    draw();
    await loaded();
    expect(separators()).toBe(1);
    expect(heights()).toEqual(["max-h-96"]);
  });

  it("has no separator and a region of 192px", async () => {
    render(
      <QueryClientProvider client={client}>
        <ReleaseNotes
          offer="v0.5.0"
          checking={false}
          separator={false}
          regionClassName="max-h-48"
        />
      </QueryClientProvider>,
    );
    await loaded();
    expect(separators()).toBe(0);
    expect(heights()).toEqual(["max-h-48"]);
  });
});
