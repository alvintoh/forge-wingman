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

// overview is the Overview's PROJECTS section as a server draws it.
async function overview(read: ProjectsRead = READ): Promise<string> {
  const root = createRootRoute();
  const route = createRoute({
    getParentRoute: () => root,
    path: "/",
    validateSearch: validateProjectSearch,
    component: () => <ProjectsSection className="" read={read} />,
  });
  const router = createRouter({
    routeTree: root.addChildren([route]),
    history: createMemoryHistory({ initialEntries: ["/"] }),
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

// The status lines of each project, as the Overview drew them before the Projects page could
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

  it("link to the Projects page at three projects or fewer", async () => {
    const html = await overview();
    expect(html).toContain('href="/projects"');
    expect(html).toContain("See all <!-- -->3<!-- --> <!-- -->projects");
  });

  it("name a single project in the singular", async () => {
    const one = PROJECTS.slice(0, 1);
    const html = await overview({ ...READ, state: { ...READ.state, total: 1, projects: one } });
    expect(html).toContain("See all <!-- -->1<!-- --> <!-- -->project<");
  });

  it("offer no link to the Projects page when no project is listed", async () => {
    const html = await overview({ ...READ, state: { ...READ.state, total: 0, projects: [] } });
    expect(html).not.toContain('href="/projects"');
  });
});
