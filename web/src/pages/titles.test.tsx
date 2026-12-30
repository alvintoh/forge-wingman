import { describe, expect, it, mock } from "bun:test";
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from "@tanstack/react-router";
import { renderToString } from "react-dom/server";
import { PageHeader } from "../header";
import { type Inbox, InboxProvider } from "../inbox";
import { InboxContext } from "../inbox-context";
import { useCancels } from "../inbox/cancel-state";
import { useMerges } from "../inbox/merge-state";
import { useRetries } from "../inbox/retry-state";
import * as projectList from "../project-list";
import type { Project, ProjectsRead } from "../project-list";
import { validateProjectSearch } from "../project-search";
import * as readHook from "../stats/use-read";
import autonomyFixture from "../../fixtures/autonomy.json";
import { Run } from "./run";

// No server render runs a read's effects, and the Overview's dialogs portal into a document body it
// has none of: the reads a screen can fail through hand back their failure, and the dialogs are left
// out of the tree. bun does not hoist mock.module, so the screens are imported once these are in
// place.
mock.module("../inbox/merge-dialog", () => ({ MergeDialog: () => null }));
mock.module("../inbox/retry-dialog", () => ({ RetryDialog: () => null }));
mock.module("../inbox/cancel-dialog", () => ({ CancelDialog: () => null }));
mock.module("../inbox/row-sheet", () => ({ RowSheet: () => null }));

const realUseProjects = projectList.useProjects;
const realUseRead = readHook.useRead;

// failing draws every stubbed read as the failure it can be.
let failing = false;
// listing, when set, is the project list a screen is handed in place of its own read.
let listing: ProjectsRead | null = null;
// served answers a read of a url it holds with that body, as the endpoint would have.
let served: ReadonlyMap<string, unknown> = new Map();

const FAILED_PROJECTS: ProjectsRead = {
  state: { status: "error", total: 0, projects: [], readAt: 0, stale: false },
  fetching: false,
  refresh: () => {},
  retry: () => {},
};

mock.module("../project-list", () => ({
  ...projectList,
  useProjects: () => listing ?? (failing ? FAILED_PROJECTS : realUseProjects()),
}));

mock.module("../stats/use-read", () => ({
  ...readHook,
  useRead: <T,>(url: string | null, guard: (body: unknown) => body is T, token: string) => {
    if (failing) {
      return { status: "error" as const, url: String(url), reload: () => {} };
    }
    const body = url === null ? undefined : served.get(url);
    if (url !== null && body !== undefined && guard(body)) {
      return { status: "ready" as const, body, url, reload: () => {} };
    }
    return realUseRead(url, guard, token);
  },
}));

const { ProjectFilterColumn } = await import("../project-filter-card");
const { Autonomy } = await import("./autonomy");
const { Configuration } = await import("./config");
const { Inbox } = await import("./overview");
const { Plans, PlansPageView } = await import("./plans");
const { Stats } = await import("./stats");

const FAILED_INBOX: Inbox["state"] = {
  status: "error",
  runs: [],
  readAt: 0,
  askedAt: 0,
  stale: false,
};
const FATE_OF = () => new Promise<never>(() => {});

// FailedInbox provides the inbox as a failed read, which a server render never reaches: it holds no
// effects, so the read it would have made is handed in.
function FailedInbox({ children }: { children: React.ReactNode }) {
  const merges = useMerges(FATE_OF, () => {});
  const retries = useRetries(FATE_OF, () => {}, merges.announce);
  const cancels = useCancels(
    FATE_OF,
    () => {},
    merges.announce,
    () => {},
  );
  return (
    <InboxContext
      value={{
        state: FAILED_INBOX,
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

// One page-title style, on every screen: 22px/600 ink on a 30px line, so the capitals start where a
// section caption's did.
const TITLE_CLASSES = ["text-title", "leading-7.5", "font-semibold", "text-ink"];

const SCREENS = [
  // The Overview's columns sit 16px off the menu; its title keeps the header's gutter, as the
  // other screens' do.
  { path: "/", title: "Overview", page: <Inbox />, classes: ["px-padx", ...TITLE_CLASSES] },
  { path: "/stats", title: "Statistics", page: <Stats />, classes: TITLE_CLASSES },
  { path: "/autonomy", title: "Autonomy", page: <Autonomy />, classes: TITLE_CLASSES },
  { path: "/plans", title: "Plans", page: <Plans />, classes: TITLE_CLASSES },
  { path: "/config", title: "Configuration", page: <Configuration />, classes: TITLE_CLASSES },
  // The /projects address is the Overview with the Projects modal open, whose title is its h2.
  { path: "/projects", title: "Overview", page: <Inbox />, classes: ["px-padx", ...TITLE_CLASSES] },
];

// The h1s a page draws, each with its text and classes. A server render marks where one text node
// meets another with an empty comment, which is not part of the text.
function headings(html: string): { text: string; classes: string[] }[] {
  return [...html.matchAll(/<h1([^>]*)>(.*?)<\/h1>/g)].map((m) => {
    const className = (m[1] ?? "").match(/class="([^"]*)"/)?.[1] ?? "";
    return { text: (m[2] ?? "").replaceAll("<!-- -->", ""), classes: className.split(" ") };
  });
}

// The header's name, with the tag it is drawn in and its classes.
function name(html: string): { tag: string; classes: string[] } {
  const match = html.match(/<(p|h1)([^>]*)>Forge Wingman<\/(?:p|h1)>/);
  if (match === null) {
    throw new Error("the header draws no name");
  }
  const [, tag = "", attributes = ""] = match;
  const className = attributes.match(/class="([^"]*)"/)?.[1] ?? "";
  return { tag, classes: className.split(" ") };
}

// screenAt is the screen the menu names at a path.
function screenAt(path: string) {
  const found = SCREENS.find((screen) => screen.path === path);
  if (found === undefined) {
    throw new Error(`no screen is drawn at ${path}`);
  }
  return found;
}

type InboxHolder = (props: { children: React.ReactNode }) => React.ReactElement;

// screen is the header and the page at one route, as every screen is drawn, opened at url: a route
// with a parameter is declared by its pattern and opened at one address that fills it.
async function screen(
  path: string,
  page: React.ReactNode,
  Box: InboxHolder = InboxProvider,
  url: string = path,
): Promise<string> {
  const root = createRootRoute();
  const route = createRoute({
    getParentRoute: () => root,
    path,
    validateSearch: validateProjectSearch,
    component: () => (
      <>
        <PageHeader menu={null} />
        {page}
      </>
    ),
  });
  const router = createRouter({
    routeTree: root.addChildren([route]),
    history: createMemoryHistory({ initialEntries: [url] }),
  });
  await router.load();
  return renderToString(
    <Box>
      <RouterProvider router={router} />
    </Box>,
  );
}

const LISTED_PROJECT: Project = {
  repository: "alvintoh/forge-wingman",
  linear_project: "Forge Wingman",
  added_at: "2026-10-01T00:00:00Z",
  paused: false,
  reach: { status: "reachable" },
  snapshot: null,
  queue: { in_flight: 0, held: 0 },
};

const LISTED: ProjectsRead = {
  state: { status: "ready", total: 1, projects: [LISTED_PROJECT], readAt: 0, stale: false },
  fetching: false,
  refresh: () => {},
  retry: () => {},
};

// listed is a screen drawn with its project list read.
async function listed(path: string, page: React.ReactNode) {
  listing = LISTED;
  try {
    return await screen(path, page);
  } finally {
    listing = null;
  }
}

// answered is a screen drawn with its project list read and the reads in reads answered, opened at url.
async function answered(
  path: string,
  url: string,
  page: React.ReactNode,
  reads: Map<string, unknown>,
) {
  listing = LISTED;
  served = reads;
  try {
    return await screen(path, page, InboxProvider, url);
  } finally {
    listing = null;
    served = new Map();
  }
}

// failed is a screen drawn as it is when its reads fail.
async function failed(path: string, page: React.ReactNode, Box: InboxHolder = InboxProvider) {
  failing = true;
  try {
    return await screen(path, page, Box);
  } finally {
    failing = false;
  }
}

describe("the page titles", () => {
  for (const { path, title, page, classes } of SCREENS) {
    it(`heads ${path} with one h1, ${title}, in the page-title style`, async () => {
      const heads = headings(await screen(path, page));
      expect(heads).toHaveLength(1);
      const head = heads[0];
      expect(head?.text).toBe(title);
      // One title style on every screen, and never a caption's: its mono label, tracking and caps
      // would arrive here as extra tokens.
      expect(head?.classes).toEqual(classes);
    });
  }

  it("keeps the Configuration title's id, which its section is labelled by", async () => {
    const html = await screen("/config", screenAt("/config").page);
    expect(html).toContain('aria-labelledby="config-title"');
    expect(headings(html).map((head) => head.text)).toEqual(["Configuration"]);
    expect(html).toContain('<h1 id="config-title"');
  });

  it("keeps the Overview's title while its reads fail", async () => {
    const html = await failed("/", <Inbox />, FailedInbox);
    expect(headings(html).map((head) => head.text)).toEqual(["Overview"]);
    expect(html).toContain("The inbox could not be read.");
    expect(html).toContain("The projects could not be read.");
  });

  it("keeps the Statistics title while its reads fail", async () => {
    const html = await failed("/stats", <Stats />);
    expect(headings(html).map((head) => head.text)).toEqual(["Statistics"]);
    expect(html).toContain("The projects could not be read.");
  });

  describe("the Autonomy auto-merge card", () => {
    const pooledRead = {
      ...autonomyFixture,
      auto_merge_projects: [
        { repository: "alvintoh/forge-wingman", effective: false, reason: "repository-off" },
      ],
      rewrite: {
        ...autonomyFixture.rewrite,
        by_repo: [
          {
            ...autonomyFixture.rewrite.by_repo[0],
            repo: "alvintoh/forge-wingman",
            tiles: [{ ...autonomyFixture.rewrite.tiles[0], rate: "7.5%" }],
          },
        ],
      },
    };
    const scoped = "/api/autonomy?repo=alvintoh%2Fforge-wingman";
    const reads = new Map<string, unknown>([
      ["/api/autonomy", pooledRead],
      [scoped, autonomyFixture],
    ]);
    const chosenUrl = "/autonomy?project=alvintoh%2Fforge-wingman";
    const shown = (html: string) =>
      /<span class="col-start-1 row-start-1 min-w-0 wrap-anywhere">([^<]*)<\/span>/.exec(html)?.[1];

    it("is its cell's first element, with no label above it, whichever project is chosen", async () => {
      const first =
        /<div class="min-w-0 @\[51\.25rem\]:col-start-1 @\[51\.25rem\]:row-start-1"><section aria-labelledby="auto-merge-card"/;
      expect(await answered("/autonomy", "/autonomy", <Autonomy />, reads)).toMatch(first);
      expect(await answered("/autonomy", chosenUrl, <Autonomy />, reads)).toMatch(first);
    });

    it("reads all projects, and the pooled state and rate, with no project chosen", async () => {
      const html = await answered("/autonomy", "/autonomy", <Autonomy />, reads);
      expect(html).toContain("auto-merge (all projects)</h2>");
      expect(html).toContain(">Auto-merge is on<");
      expect(shown(html)).toStartWith("On: 12.2% rewrite rate over the last 30 merged PRs");
    });

    it("reads the chosen project's own state and rate from the page's own read", async () => {
      const html = await answered("/autonomy", chosenUrl, <Autonomy />, reads);
      expect(html).toContain('aria-label="auto-merge (forge-wingman)"');
      expect(html).toContain(">Auto-merge is off<");
      expect(shown(html)).toBe(
        "Off: not switched on for this project; 7.5% rewrite rate over its last 30 merged PRs",
      );
      expect(html).toContain('href="/config?project=alvintoh%2Fforge-wingman"');
    });

    it("keeps the project's own state when its own figures cannot be read", async () => {
      const without = new Map<string, unknown>([
        ["/api/autonomy", pooledRead],
        [scoped, { ...autonomyFixture, rewrite: null }],
      ]);
      const html = await answered("/autonomy", chosenUrl, <Autonomy />, without);
      expect(html).toContain('aria-label="auto-merge (forge-wingman)"');
      expect(shown(html)).toStartWith("Off: not switched on for this project; 7.5%");
    });

    it("keeps the rate paragraph one shrinkable column so the sizer cannot widen the page", async () => {
      const html = await answered("/autonomy", "/autonomy", <Autonomy />, reads);
      expect(html).toContain('<p class="mt-1 grid grid-cols-1 ');
    });
  });

  it("keeps the Autonomy title while its reads fail", async () => {
    const html = await failed("/autonomy", <Autonomy />);
    expect(headings(html).map((head) => head.text)).toEqual(["Autonomy"]);
    expect(html).toContain("The auto-merge state could not be read.");
  });

  it("keeps the Configuration title while its reads fail", async () => {
    const html = await failed("/config", <Configuration />);
    expect(headings(html).map((head) => head.text)).toEqual(["Configuration"]);
    expect(html).toContain("The auto-merge state could not be read.");
  });

  describe("a project's settings window on Configuration", () => {
    const at = (search: string) =>
      answered("/config", `/config${search}`, <Configuration />, new Map());

    it("is open for the listed project the address names, whatever case it is spelt in", async () => {
      for (const named of ["alvintoh%2Fforge-wingman", "Alvintoh%2FForge-Wingman"]) {
        const html = await at(`?project=${named}`);
        expect(html).toMatch(/<dialog[^>]*aria-label="forge-wingman settings"/);
      }
    });

    it("stays shut with no project named, and for one the list does not hold", async () => {
      expect(await at("")).not.toContain("<dialog");
      expect(await at("?project=acme%2Fgone")).not.toContain("<dialog");
    });

    it("waits for the list on a load straight onto the address", async () => {
      const html = await screen(
        "/config",
        <Configuration />,
        InboxProvider,
        "/config?project=alvintoh%2Fforge-wingman",
      );
      expect(html).toContain("Reading the projects…");
      expect(html).not.toContain("<dialog");
    });

    it("says the project's Auto-merge is held while the page's is off", async () => {
      const off = {
        ...autonomyFixture,
        auto_merge: { ...autonomyFixture.auto_merge, switch_on: false },
      };
      const switched = { ...LISTED_PROJECT, auto_merge: true, clear_blockers: true };
      listing = { ...LISTED, state: { ...LISTED.state, projects: [switched] } };
      served = new Map([["/api/autonomy", off]]);
      const url = "/config?project=alvintoh%2Fforge-wingman";
      try {
        const html = await screen("/config", <Configuration />, InboxProvider, url);
        expect(html).toContain("No effect now: Auto-merge on Configuration is off.");
        expect(html).toContain(
          "Auto-merge on (off above), Auto-clear blockers and mark merged tickets Done on",
        );
      } finally {
        listing = null;
        served = new Map();
      }
    });
  });

  it("keeps the Plans title over a view drawn from a failed read", () => {
    const html = renderToString(
      <PlansPageView
        catalogue={{ status: "error", url: "/api/plans" }}
        figures="none"
        choice={null}
        compared={null}
        onPick={() => {}}
        onRetry={() => {}}
      />,
    );
    expect(headings(html).map((head) => head.text)).toEqual(["Plans"]);
  });
});

describe("the header", () => {
  for (const path of ["/", "/stats"]) {
    it(`names the app in a paragraph on ${path}, leaving the page's title as the only h1`, async () => {
      const { title, page } = screenAt(path);
      const html = await screen(path, page);
      expect(name(html).tag).toBe("p");
      expect(headings(html).map((head) => head.text)).toEqual([title]);
    });
  }

  it("draws the Overview's title above the running now label", async () => {
    const html = await screen("/", screenAt("/").page);
    expect(html.indexOf(">Overview</h1>")).toBeLessThan(html.indexOf("running now"));
  });

  it("starts the Statistics cards level with the filter card, which only the desktop draws", async () => {
    const html = await screen("/stats", screenAt("/stats").page);
    // The classes of every block after the title, in the order the page draws them.
    const tags = [
      ...html
        .slice(html.indexOf(">Statistics</h1>"))
        .matchAll(/<(div|section)[^>]*class="([^"]*)"/g),
    ].map((m) => m[2] ?? "");
    const columns = tags.find((c) => c.includes("grid-cols-[minmax(0,1fr)_23rem]"))?.split(" ");
    const body = tags.find((c) => c.includes("@[51.25rem]:col-start-1"))?.split(" ");
    const filter = tags.find((c) => c.includes("@[51.25rem]:col-start-2"))?.split(" ");
    expect(columns).not.toContain("@[51.25rem]:grid-rows-[auto_auto]");
    expect(body).not.toContain("@[51.25rem]:row-start-2");
    expect(body).not.toContain("@[51.25rem]:mt-4");
    // Narrower the disclosure is the filter and the card is not drawn; side by side its top is the
    // first card's, at the card's own height.
    expect(filter).toEqual(
      expect.arrayContaining(["hidden", "@[51.25rem]:block", "@[51.25rem]:self-start"]),
    );
    expect(filter).not.toContain("mt-4");
    expect(filter).not.toContain("@[51.25rem]:row-span-2");
    expect(filter).not.toContain("@[51.25rem]:grid-rows-subgrid");
  });

  it("sets the name at 17px under md and the 34px hero from md up", async () => {
    const classes = name(await screen("/stats", screenAt("/stats").page)).classes;
    expect(classes).toContain("text-head");
    expect(classes).toContain("md:text-hero");
    expect(classes).not.toContain("text-title");
  });
});

describe("the run screen", () => {
  it("keeps its own heading, the only h1 under the header", async () => {
    const html = await screen("/runs/$runId", <Run />, InboxProvider, "/runs/abc");
    expect(name(html).tag).toBe("p");
    expect(headings(html).map((head) => head.text)).toEqual(["Run abc"]);
  });
});

// filterCard is the Statistics filter card: its section's classes, opened by the h2 it is labelled
// by, and what follows that caption.
function filterCard(html: string): { card: string[]; caption: string[]; next: string[] } {
  const match = html.match(
    /<section aria-labelledby="([^"]+)" class="([^"]*)"><h2 id="\1" class="([^"]*)">projects<\/h2><[a-z]+[^>]*class="([^"]*)"/,
  );
  if (match === null) {
    throw new Error("no section opens with the projects caption it is labelled by");
  }
  const [, , card = "", caption = "", next = ""] = match;
  return { card: card.split(" "), caption: caption.split(" "), next: next.split(" ") };
}

const CARD_CAPTION = ["font-mono", "text-label", "font-semibold", "tracking-[1.4px]", "uppercase"];

describe("the Statistics filter card", () => {
  it("opens with its projects caption, the rows 8px under it", async () => {
    const html = await listed("/stats", screenAt("/stats").page);
    const { card, caption, next } = filterCard(html);
    expect(card).toEqual(expect.arrayContaining(["card-frame", "pt-6"]));
    expect(caption).toEqual([...CARD_CAPTION, "text-ink2"]);
    expect(next).toEqual(["mt-2", "pb-1.25"]);
    expect(html).toContain("All projects");
    // No caption sits above the card.
    expect(html).not.toContain(">PROJECTS</h2>");
  });

  it("keeps its caption while the projects load, ending 24px under the line", async () => {
    const html = await screen("/stats", screenAt("/stats").page);
    const { card, next } = filterCard(html);
    expect(card).toContain("card-frame");
    expect(next).toEqual(["mt-2", "pb-6", "text-body"]);
    expect(html).toContain("Reading the projects…");
  });

  it("keeps its caption when the projects cannot be read, ending 24px under the pill", async () => {
    const html = await failed("/stats", screenAt("/stats").page);
    const { card, next } = filterCard(html);
    expect(card).toContain("card-frame");
    expect(next).toEqual(["mt-2", "pb-6"]);
    expect(html).toContain("The projects could not be read.");
  });
});

describe("Autonomy's filter column", () => {
  it("keeps the projects caption above its card, hidden from the split width", () => {
    const html = renderToString(
      <ProjectFilterColumn
        state={LISTED.state}
        retry={() => {}}
        known={undefined}
        onChoose={() => {}}
        captionAbove
      />,
    );
    const heading = html.match(/<div class="([^"]*)"><h2 id="[^"]+"[^>]*>PROJECTS<\/h2>/);
    expect(heading?.[1].split(" ")).toContain("@[51.25rem]:hidden");
    expect(html.indexOf(">PROJECTS</h2>")).toBeLessThan(html.indexOf("card-frame"));
  });
});

describe("the filter card with no project listed", () => {
  it("keeps its caption inside the card over the empty sentence", () => {
    const html = renderToString(
      <ProjectFilterColumn
        state={{ ...LISTED.state, total: 0, projects: [] }}
        retry={() => {}}
        known={undefined}
        onChoose={() => {}}
      />,
    );
    const { card } = filterCard(html);
    expect(card).toContain("card-frame");
    expect(html).toContain("No project is listed.");
  });
});

const SIX: Project[] = ["a", "b", "c", "d", "e", "f"].map((name) => ({
  ...LISTED_PROJECT,
  repository: `alvintoh/${name}`,
}));
const SIX_STATE: ProjectsRead["state"] = { ...LISTED.state, total: 6, projects: SIX };

// rowOf is the filter card's row naming one project, from its list item to the next.
function rowOf(html: string, name: string): string {
  return html.split("<li").find((item) => item.includes(`>${name}</span>`)) ?? "";
}

describe("the filter card's rows", () => {
  const ORDER = ["All projects", ...SIX.map((p) => p.repository.split("/")[1])];

  // names is the filter card's rows, top to bottom, with the filled dot's row.
  function rows(known: Project | undefined): { names: string[]; html: string } {
    const html = renderToString(
      <ProjectFilterColumn state={SIX_STATE} retry={() => {}} known={known} onChoose={() => {}} />,
    );
    const names = [...html.matchAll(/font-semibold text-ink">([a-z ]+)<\/span>/gi)].map(
      (m) => m[1],
    );
    return { names, html };
  }

  it("list every project in one order, whichever is chosen, with no Show all link", () => {
    for (const known of [undefined, SIX[0], SIX[5]]) {
      const { names, html } = rows(known);
      expect(names).toEqual(ORDER);
      expect(html).not.toContain("Show all");
      expect(html).not.toContain("Show fewer");
    }
    expect(rowOf(rows(SIX[5]).html, "f")).toContain('aria-checked="true"');
    expect(rowOf(rows(SIX[5]).html, "a")).toContain('aria-checked="false"');
  });

  it("end every state chip on the card's inner edge, the name taking the room", () => {
    const running: Project = { ...LISTED_PROJECT, queue: { in_flight: 1, held: 0 } };
    const html = renderToString(
      <ProjectFilterColumn
        state={{ ...LISTED.state, projects: [running] }}
        retry={() => {}}
        known={undefined}
        onChoose={() => {}}
      />,
    );
    const row = rowOf(html, "forge-wingman");
    expect(row).toContain(">RUNNING<");
    expect(row).toMatch(/<span id="[^"]+" class="mr-auto min-w-0 truncate/);
  });
});

describe("the phone's project filter", () => {
  it("opens the Overview, closed, above the running now section, hidden from the split width", async () => {
    const html = await listed("/", screenAt("/").page);
    const toggle = html.match(
      /<div class="([^"]*)"><div class="card-frame[^"]*"><button type="button" aria-expanded="false"/,
    );
    expect(toggle?.[1].split(" ")).toContain("@[51.25rem]:hidden");
    expect(html.indexOf(">Project</span>")).toBeGreaterThan(-1);
    expect(html.indexOf(">Project</span>")).toBeLessThan(html.indexOf("running now"));
  });

  it("opens Autonomy, closed, above the auto-merge state, and leaves the filter card to the desktop", async () => {
    const html = await listed("/autonomy", screenAt("/autonomy").page);
    const toggle = html.match(/<div class="([^"]*)"><button type="button" aria-expanded="false"/);
    expect(toggle?.[1].split(" ")).toEqual(expect.arrayContaining(["mt-6", "@[51.25rem]:hidden"]));
    expect(html.indexOf(">Project</span>")).toBeGreaterThan(-1);
    expect(html.indexOf(">Project</span>")).toBeLessThan(
      html.indexOf("Reading the auto-merge state"),
    );
    const column = html.match(/<div class="([^"]*@\[51\.25rem\]:col-start-2[^"]*)"/);
    expect(column?.[1].split(" ")).toEqual(expect.arrayContaining(["hidden", "@[51.25rem]:block"]));
  });

  it("draws no disclosure on Autonomy when its read fails, nothing there to narrow", async () => {
    const html = await failed("/autonomy", screenAt("/autonomy").page);
    expect(html).toContain("The auto-merge state could not be read.");
    expect(html).not.toContain(">Project</span>");
  });
});
