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
import type { PhaseSnapshot, Project, ProjectsRead, WaitingTicket } from "./project-list";
import { validateProjectSearch } from "./project-search";
import * as pageWidth from "./use-page-wide";

// A server render has no document body for the card's dialogs to portal into, so they are left out.
// A test of a dialog's words sets portals, which draws each dialog where it stands.
let portals = false;
mock.module("react-dom", () => ({
  ...reactDom,
  createPortal: (node: React.ReactNode) => (portals ? node : null),
}));
// No server render measures the page; a test sets the width the card is told it has.
let pageWide = true;
mock.module("./use-page-wide", () => ({
  ...pageWidth,
  usePageWide: () => ({ ref: { current: null }, wide: pageWide }),
}));
const { ProjectEntry, ProjectsSection } = await import("./projects");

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

const FATE_OF = () => new Promise<never>(() => {});

// ReadInbox hands the section an inbox read that has settled, so it draws.
function ReadInbox({ children }: { children: React.ReactNode }) {
  const merges = useMerges(FATE_OF, () => {});
  const retries = useRetries(FATE_OF, () => {}, merges.announce);
  const cancels = useCancels(
    FATE_OF,
    () => {},
    merges.announce,
    () => {},
  );
  const state: Inbox["state"] = {
    status: "ready",
    runs: [],
    readAt: READ_AT,
    askedAt: READ_AT,
    stale: false,
  };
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
async function overview(read: ProjectsRead = READ, path = "/", url = path): Promise<string> {
  const root = createRootRoute();
  const route = createRoute({
    getParentRoute: () => root,
    path,
    validateSearch: validateProjectSearch,
    component: () => <ProjectsSection className="" read={read} />,
  });
  const router = createRouter({
    routeTree: root.addChildren([route]),
    history: createMemoryHistory({ initialEntries: [url] }),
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

const FIVE = ["a", "b", "c", "d", "e"].map((name) => project(`alvintoh/${name}`, snapshot()));
const FIVE_READ: ProjectsRead = {
  ...READ,
  state: { ...READ.state, total: FIVE.length, projects: FIVE },
};

// entry is the markup of the Overview card's list item for one repository.
function entry(html: string, repository: string): string {
  return html.split("<li").find((item) => item.includes(`aria-label="${repository}"`)) ?? "";
}

describe("the Overview's project filter", () => {
  it("lists the first three, then a chosen project that ranks lower, its dot filled", async () => {
    const html = await overview(FIVE_READ, "/", "/?project=alvintoh/e");
    for (const name of ["a", "b", "c", "e"]) {
      expect(html).toContain(`aria-label="alvintoh/${name}"`);
    }
    expect(html).not.toContain('aria-label="alvintoh/d"');
    expect(entry(html, "alvintoh/e")).toContain('aria-checked="true"');
    expect(entry(html, "alvintoh/a")).toContain('aria-checked="false"');
    expect(html.indexOf('aria-label="alvintoh/c"')).toBeLessThan(
      html.indexOf('aria-label="alvintoh/e"'),
    );
  });

  it("keeps every other project listed beside a chosen one in the first three", async () => {
    const html = await overview(FIVE_READ, "/", "/?project=alvintoh/b");
    for (const name of ["a", "b", "c"]) {
      expect(html).toContain(`aria-label="alvintoh/${name}"`);
    }
    expect(html).not.toContain('aria-label="alvintoh/e"');
    expect(entry(html, "alvintoh/b")).toContain('aria-checked="true"');
  });

  it("hides its radios and their indent narrower than the page's split, where the page's disclosure filters", async () => {
    const html = await overview();
    expect(html).toContain(
      '<li role="none" class="border-b border-hair @max-[51.25rem]/page:hidden">',
    );
    const first = entry(html, "alvintoh/finished");
    expect(first).toContain("pl-8 @max-[51.25rem]/page:pl-0");
    expect(first).toContain('<span class="contents @max-[51.25rem]/page:hidden"><button');
  });
});

describe("the Overview's project filter list", () => {
  // narrow is the section drawn as on a page narrower than the split.
  async function narrow(): Promise<string> {
    pageWide = false;
    try {
      return await overview();
    } finally {
      pageWide = true;
    }
  }

  it("is a radio group, its items presentational, on a page at least the split wide", async () => {
    const html = await overview();
    expect(html).toContain('<ul role="radiogroup" aria-label="Project filter">');
    expect(entry(html, "alvintoh/finished")).toMatch(/^ role="none"/);
  });

  it("is a plain list on a narrower page, where its radios are hidden", async () => {
    const html = await narrow();
    expect(html).not.toContain('role="radiogroup"');
    expect(html).not.toContain('aria-label="Project filter"');
    expect(html).not.toContain('role="none"');
    expect(entry(html, "alvintoh/finished")).toContain("alvintoh/finished");
  });
});

describe("a project row's state chip", () => {
  const checking = { ...project("alvintoh/checking", snapshot()), reach: { status: "checking" } };
  const stopped = { ...project("alvintoh/stopped", snapshot()), paused: true };
  const read: ProjectsRead = {
    ...READ,
    state: { ...READ.state, total: 2, projects: [checking, stopped] },
  };

  it("ends 12px left of the control's slot, which a row with no control keeps empty", async () => {
    const html = await overview(read);
    const slot =
      /<span style="width:[^"]*" class="relative ml-auto shrink-0 justify-end font-mono text-micro ([^"]*)">/;
    const held = entry(html, "alvintoh/stopped");
    expect(held.match(slot)?.[1]).toBe("flex");
    expect(held).toContain(">RESUME<");
    const idle = entry(html, "alvintoh/checking");
    expect(idle.match(slot)?.[1]).toBe("hidden @min-[17rem]:flex");
    expect(idle).toContain(">CHECKING<");
    expect(idle).toContain("gap-x-3");
    for (const row of [held, idle]) {
      expect(row).toMatch(
        /<div class="flex min-h-11 min-w-0 grow items-center gap-2.5"><h3[^>]*class="mr-auto /,
      );
    }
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

  it("pads REMOVE sections 22px under the last line box and keeps Overview sections at 16px", async () => {
    const running = {
      ...project(
        "alvintoh/running",
        snapshot({
          current: "Phase 1",
          in_flight: [{ id: "DEMO-1", title: "Run it", stage: "build" }],
        }),
      ),
      queue: { in_flight: 1, held: 0 },
    };
    const stopped = {
      ...project("alvintoh/stopped", snapshot({ current: "Phase 1" })),
      paused: true,
    };
    const finished = project("alvintoh/finished", snapshot());
    const projects = [running, stopped, finished];
    const read: ProjectsRead = {
      ...READ,
      state: { ...READ.state, total: projects.length, projects },
    };
    const html = await overview(read, "/projects");
    const dialog = modal(html);
    for (const { repository } of projects) {
      const row = entry(dialog, repository);
      const tag = row.split(">")[0] ?? "";
      expect(tag).toContain("pb-[22px]");
      expect(tag).not.toContain("pb-4");
      // REMOVE's own cell and 44px hit area, not the STOP/RESUME or Details controls.
      const at = row.indexOf('class="relative h-4 self-end');
      expect(at).toBeGreaterThan(-1);
      const cell = row.slice(at);
      expect(cell).toContain(`aria-label="Remove ${repository}"`);
      expect(cell).toContain("min-h-11 min-w-11");
      expect(cell).toContain("h-7");
    }
    const end = html.indexOf("</dialog>");
    expect(end).toBeGreaterThan(-1);
    const overviewCard = html.slice(end + "</dialog>".length);
    for (const { repository } of projects) {
      const tag = entry(overviewCard, repository).split(">")[0] ?? "";
      expect(tag).toContain("pb-4");
      expect(tag).not.toContain("pb-[22px]");
    }
  });

  it("keeps below-grid content inside the REMOVE cell, with TRY AGAIN's hit area out of the row", async () => {
    const unreadable = project("alvintoh/unreadable", snapshot({ unreadable: true }));
    const noticed = {
      ...project("alvintoh/noticed", snapshot()),
      start_requested_at: "2026-11-01T00:00:00Z",
    };
    const finished = project("alvintoh/finished", snapshot());
    const projects = [unreadable, noticed, finished];
    const read: ProjectsRead = {
      ...READ,
      state: { ...READ.state, total: projects.length, projects },
    };
    const html = await overview(read, "/projects");
    const dialog = modal(html);
    for (const [repository, phrase] of [
      ["alvintoh/unreadable", "The phases could not be read"],
      ["alvintoh/noticed", "Start requested, delegates on the next poll."],
    ] as const) {
      const row = entry(dialog, repository);
      const content = row.indexOf(phrase);
      const pill = row.indexOf('class="relative h-4 self-end');
      expect(content).toBeGreaterThan(-1);
      expect(pill).toBeGreaterThan(content);
    }
    expect(entry(dialog, "alvintoh/unreadable")).toContain('class="relative flex -my-3.5"');
    const end = html.indexOf("</dialog>");
    expect(end).toBeGreaterThan(-1);
    const overviewUnreadable = entry(html.slice(end + "</dialog>".length), "alvintoh/unreadable");
    expect(overviewUnreadable).toContain('class="relative flex"');
    expect(overviewUnreadable).not.toContain("-my-3.5");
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

describe("a project whose tickets wait on a blocker", () => {
  const WAITING: WaitingTicket[] = [
    {
      id: "FRG-620",
      title: "The blocked ticket",
      blocker_id: "FRG-611",
      blocker_title: "b",
      reason: "merge",
      stage: "",
      phase: "",
      needs_me: true,
    },
  ];
  const busy = (over: Partial<PhaseSnapshot>): Project => ({
    ...project("acme/widgets", snapshot({ current: "Phase 1", queued: 2, ...over })),
    queue: { in_flight: 1, held: 0 },
  });
  const read = (one: Project): ProjectsRead => ({
    ...READ,
    state: { ...READ.state, total: 1, projects: [one] },
  });
  // The Overview's row and the Projects window's row for the one project.
  async function rows(one: Project) {
    const html = await overview(read(one), "/projects");
    const end = html.indexOf("</dialog>");
    return {
      window: entry(modal(html), one.repository),
      card: entry(html.slice(end), one.repository),
    };
  }
  const LINE = "1 waits on a blocker; 1 needs you";
  const line = (html: string, words: string) =>
    new RegExp(`<p class="([^"]*)">${words}</p>`).exec(html)?.[1]?.trim();

  it("shows the waiting line on the Overview and leaves the in flight line to Details at every width", async () => {
    const { card } = await rows(busy({ waiting: WAITING }));
    expect(line(card, LINE)).toBe("");
    expect(line(card, "1 in flight, 2 queued")).toBeUndefined();
    // The activity still ends the row, in the muted colour where it is wide.
    expect(line(card, "Active 2d ago")).toBe("hidden @md:block @md:text-muted");
    expect(card).toContain('aria-label="Details: what is running and what waits in acme/widgets"');
  });

  it("shows both in the Projects window, the in flight line only where it is wide", async () => {
    const { window } = await rows(busy({ waiting: WAITING }));
    expect(line(window, LINE)).toBe("");
    expect(line(window, "1 in flight, 2 queued")).toBe("hidden @md:block");
  });

  it("is drawn exactly as today with the new fields absent, null or empty", async () => {
    portals = true;
    try {
      const today = await rows(busy({}));
      expect(line(today.card, "1 in flight, 2 queued")).toBe("");
      expect(today.card).not.toContain("blocker</p>");
      expect(today.card).toContain('aria-label="Details: what is running in acme/widgets"');
      expect(await rows(busy({ waiting: null, also_starts: null }))).toEqual(today);
      expect(await rows(busy({ waiting: [], also_starts: [] }))).toEqual(today);
    } finally {
      portals = false;
    }
  });

  it("offers Details whatever the state while a ticket waits, and not on an idle project without one", async () => {
    const idle = project("acme/widgets", snapshot({ current: "Phase 1" }));
    const withWaiting = (one: Project): Project => ({
      ...one,
      snapshot: snapshot({ current: "Phase 1", waiting: WAITING }),
    });
    const states = {
      idle,
      running: busy({}),
      stopped: { ...idle, paused: true },
      checking: { ...idle, reach: { status: "checking" } },
    };
    for (const one of Object.values(states)) {
      const { card, window } = await rows(withWaiting(one));
      expect(card).toContain(">Details<");
      expect(window).toContain(">Details<");
    }
    expect((await rows(idle)).card).not.toContain(">Details<");
  });

  it("adds what START also starts to its message as a paragraph of its own", async () => {
    portals = true;
    try {
      const start = async (also: string[]) => {
        const html = await overview(
          read(project("acme/widgets", snapshot({ current: "Phase 1", also_starts: also }))),
        );
        return html.slice(html.indexOf("Delegates"));
      };
      // An id is kept whole where the sentence wraps, which would otherwise split it at its hyphen.
      const id = (words: string) => `<span class="whitespace-nowrap">${words}</span>`;
      expect((await start(["FRG-611", "FRG-612"])).replaceAll("<!-- -->", "")).toContain(
        `run limits allow.</p><p class="mt-2 text-body text-ink2">Also starts 2 blockers from outside this phase: ${id("FRG-611")} and ${id("FRG-612")}.</p>`,
      );
      expect(await start([])).not.toContain("Also starts");
    } finally {
      portals = false;
    }
  });

  // open is the project's row with its Details open, on the Overview or in the Projects window.
  function open(one: Project, where: "overview" | "window"): string {
    Object.defineProperty(globalThis, "document", { value: { body: null }, configurable: true });
    try {
      return renderToString(
        <ProjectEntry
          project={one}
          all={[one]}
          now={READ_AT}
          refresh={() => {}}
          grouped={false}
          onRemoved={where === "window" ? () => {} : undefined}
          defaultOpen
        />,
      ).replaceAll("<!-- -->", "");
    } finally {
      Reflect.deleteProperty(globalThis, "document");
    }
  }
  const panel = (html: string) => html.slice(html.indexOf("mt-4 border-t border-hair pt-3"));
  const FULL = '<div class="col-span-2 col-start-1 row-start-1 min-w-0">';

  it("opens Details on what waits, mine first, worded by the project's own switch", () => {
    const [mineRow] = WAITING;
    const waiting = [
      { ...mineRow, id: "FRG-610", reason: "in-progress", needs_me: false },
      { ...mineRow, reason: "merged" },
    ];
    const html = panel(open({ ...busy({ waiting }), clear_blockers: false }, "overview"));
    expect(html).toContain("needs you:</span> it is merged. Mark it Done in Linear.");
    expect(html.indexOf("FRG-620")).toBeGreaterThan(-1);
    expect(html.indexOf("FRG-620")).toBeLessThan(html.indexOf("FRG-610"));
  });

  it("puts the moved in flight line in Details at every width on the Overview, on a phone in the window", () => {
    const one = busy({ waiting: WAITING });
    expect(panel(open(one, "overview"))).toContain("<p>1 in flight, 2 queued</p>");
    expect(panel(open(one, "overview"))).not.toContain("text-ink2 @md:hidden");
    expect(panel(open(one, "window"))).toContain("<p>1 in flight, 2 queued</p>");
    expect(panel(open(one, "window"))).toContain(
      '<div class="mb-3 text-cap text-ink2 @md:hidden">',
    );
  });

  it("gives open Details the whole width beside REMOVE only while a ticket waits", async () => {
    const waits = open(busy({ waiting: WAITING }), "window");
    expect(waits).toContain(FULL);
    expect(waits).toContain("self-end font-mono text-micro col-start-2 row-start-1");
    const today = open(busy({}), "window");
    expect(today).not.toContain("col-span-2");
    expect(today).not.toContain("row-start-1");
    expect((await rows(busy({ waiting: WAITING }))).window).not.toContain("row-start-1");
  });

  it("shuts an open Details with its button once nothing runs or waits", () => {
    const idle = (waiting: WaitingTicket[]) =>
      project("acme/widgets", snapshot({ current: "Phase 1", waiting }));
    for (const where of ["overview", "window"] as const) {
      const waits = open(idle(WAITING), where);
      expect(waits).toContain(">Hide details<");
      expect(waits).toContain("IN FLIGHT NOW");
      const over = open(idle([]), where);
      expect(over).not.toContain(">Hide details<");
      expect(over).not.toContain("IN FLIGHT NOW");
    }
  });
});
