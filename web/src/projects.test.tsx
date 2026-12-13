import { describe, expect, it, mock } from "bun:test";
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from "@tanstack/react-router";
import * as reactDom from "react-dom";
import { renderToString } from "react-dom/server";
import type { Inbox } from "./inbox";
import { InboxContext } from "./inbox-context";
import { useCancels } from "./inbox/cancel-state";
import { useMerges } from "./inbox/merge-state";
import { useRetries } from "./inbox/retry-state";
import type { PhaseSnapshot, Project, ProjectsRead } from "./project-list";
import { validateProjectSearch } from "./project-search";

// A server render has no document body for the card's dialogs to portal into, so they are left out.
mock.module("react-dom", () => ({ ...reactDom, createPortal: () => null }));
const { ProjectsSection } = await import("./projects");

const READ_AT = Date.parse("2026-11-02T00:00:00Z");

function snapshot(over: Partial<PhaseSnapshot> = {}): PhaseSnapshot {
  return {
    phases: [
      { name: "Phase 1", done: 5, total: 5 },
      { name: "Phase 2", done: 4, total: 4 },
    ],
    current: "",
    in_flight: [],
    queued: 0,
    queued_blocked: 0,
    eligible: [],
    eligible_blocked: 0,
    unreadable: false,
    reason: "",
    at: "2026-11-01T23:00:00Z",
    ...over,
  };
}

function project(repository: string, snap: PhaseSnapshot): Project {
  return {
    repository,
    linear_project: "P",
    added_at: "2026-10-01T00:00:00Z",
    paused: false,
    reach: { status: "reachable" },
    snapshot: snap,
    queue: { in_flight: 0, held: 0 },
    last_activity: "2026-10-31T00:00:00Z",
  };
}

const PROJECTS = [
  project("alvintoh/finished", snapshot()),
  project("alvintoh/no-phase", snapshot({ phases: [] })),
  project("alvintoh/unreadable", snapshot({ unreadable: true })),
];

const READ: ProjectsRead = {
  state: { status: "ready", total: 3, projects: PROJECTS, readAt: READ_AT, stale: false },
  fetching: false,
  refresh: () => {},
  retry: () => {},
};

// ReadInbox hands the section an inbox read that has settled, so it draws.
function ReadInbox({ children }: { children: React.ReactNode }) {
  const merges = useMerges(() => {});
  const retries = useRetries(() => {}, merges.announce);
  const cancels = useCancels(() => {}, merges.announce);
  const state: Inbox["state"] = { status: "ready", runs: [], readAt: READ_AT, stale: false };
  return (
    <InboxContext
      value={{
        state,
        fetching: false,
        refresh: () => {},
        retry: () => {},
        ...merges,
        ...retries,
        ...cancels,
      }}
    >
      {children}
    </InboxContext>
  );
}

// overview is the Overview's PROJECTS section as a server draws it, at `/` or at the /projects
// address that opens the Projects modal.
async function overview(read: ProjectsRead = READ, path = "/"): Promise<string> {
  const root = createRootRoute();
  const route = createRoute({
    getParentRoute: () => root,
    path,
    validateSearch: validateProjectSearch,
    component: () => <ProjectsSection className="" read={read} />,
  });
  const router = createRouter({
    routeTree: root.addChildren([route]),
    history: createMemoryHistory({ initialEntries: [path] }),
  });
  await router.load();
  // The portals' target is read before createPortal is called, so a body is lent for the render.
  Object.defineProperty(globalThis, "document", { value: { body: null }, configurable: true });
  try {
    return renderToString(
      <ReadInbox>
        <RouterProvider router={router} />
      </ReadInbox>,
    );
  } finally {
    Reflect.deleteProperty(globalThis, "document");
  }
}

// The status lines of each project, as the Overview drew them before the Projects modal could
// remove one: the same block, margin and words.
const LINES =
  '<div class="mt-1.5 text-cap leading-4 text-ink2"><p class=" @md:text-muted">Active 2d ago</p></div>';
const NO_PHASE_LINES =
  '<div class="mt-1.5 text-cap leading-4 text-ink2"><p class=" @md:text-muted">No phases yet; active 2d ago</p></div>';

describe("the Overview's projects", () => {
  it("draw a finished, a no-phase and an unreadable project as before, with no REMOVE", async () => {
    const html = await overview();
    expect(html.split(LINES)).toHaveLength(3);
    expect(html).toContain(NO_PHASE_LINES);
    expect(html).not.toContain("phases done");
    expect(html).not.toContain("-mt-[3.8px]");
    expect(html).not.toContain("REMOVE");
  });

  it("offer See all as a button that opens the Projects modal, at three projects or fewer", async () => {
    const html = await overview();
    expect(html).not.toContain("href=");
    expect(html).toMatch(
      /<button type="button" aria-haspopup="dialog"[^>]*>.*See all <!-- -->3<!-- --> <!-- -->projects/,
    );
  });

  it("name a single project in the singular", async () => {
    const one = PROJECTS.slice(0, 1);
    const html = await overview({ ...READ, state: { ...READ.state, total: 1, projects: one } });
    expect(html).toContain("See all <!-- -->1<!-- --> <!-- -->project<");
  });

  it("offer no See all when no project is listed", async () => {
    const html = await overview({ ...READ, state: { ...READ.state, total: 0, projects: [] } });
    expect(html).not.toContain("See all");
  });
});

// The modal's content, from its title to the dialog's end.
function modal(html: string): string {
  const start = html.indexOf("<dialog");
  return start < 0 ? "" : html.slice(start, html.indexOf("</dialog>", start));
}

describe("the Projects modal", () => {
  it("draws nothing inside its dialog at the Overview's own address", async () => {
    const html = await overview();
    expect(modal(html)).not.toContain("Projects");
    expect(modal(html)).not.toContain("REMOVE");
  });

  it("opens at /projects over the Overview, titled Projects, every project with REMOVE", async () => {
    const html = await overview(READ, "/projects");
    const dialog = modal(html);
    expect(dialog).toMatch(
      /<dialog aria-labelledby="([^"]+)"[^>]*>.*<h2 id="\1" tabindex="-1"[^>]*>Projects<\/h2>/s,
    );
    expect(dialog).toContain('aria-label="Close"');
    expect(dialog.split(">REMOVE<")).toHaveLength(PROJECTS.length + 1);
    expect(dialog).toContain(">ADD<");
    // The modal's card offers no See all of its own, and the Overview's card is still drawn.
    expect(dialog).not.toContain("See all");
    expect(html.slice(html.indexOf("</dialog>"))).toContain("See all <!-- -->3");
  });

  it("is a phone sheet 12px under the top and a 720px dialog from 768px", async () => {
    const dialog = modal(await overview(READ, "/projects"));
    for (const name of ["mt-3", "w-full", "h-[calc(100dvh-0.75rem)]", "md:w-180", "md:m-auto"]) {
      expect(dialog).toContain(name);
    }
  });

  it("starts its card flush under the title row, which holds the close control's 44px", async () => {
    const html = await overview(READ, "/projects");
    const dialog = modal(html);
    expect(dialog).toContain("pt-5 pb-[15px]");
    // index.css holds the page behind still while a dialog bearing it is open.
    expect(html).toMatch(/<dialog [^>]*data-lock-scroll=""/);
    expect(dialog).toContain('<div class="card-frame @container ">');
    // The Overview's card keeps its gap under the PROJECTS caption.
    expect(html.slice(html.indexOf("</dialog>"))).toContain('class="card-frame @container mt-4"');
  });

  it("puts a stale read's line above its card, then the card's gap", async () => {
    const stale = { ...READ, state: { ...READ.state, stale: true } };
    const dialog = modal(await overview(stale, "/projects"));
    expect(dialog).toContain('<p role="status" class="text-cap text-defer">');
    expect(dialog).toContain('class="card-frame @container mt-4"');
  });

  it("makes the PROJECTS caption a focus target for a close with no See all", async () => {
    const html = await overview();
    expect(html).toContain('id="projects-heading" tabindex="-1"');
  });

  it("keeps its title row out of the list that scrolls", async () => {
    const dialog = modal(await overview(READ, "/projects"));
    const head = dialog.indexOf("<h2");
    const body = dialog.indexOf("overflow-y-auto");
    expect(head).toBeGreaterThan(-1);
    expect(body).toBeGreaterThan(head);
    expect(dialog.slice(body)).not.toContain("<h2");
  });
});
