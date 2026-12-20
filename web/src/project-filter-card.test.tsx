import { describe, expect, it } from "bun:test";
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from "@tanstack/react-router";
import { renderToStaticMarkup, renderToString } from "react-dom/server";
import { validateProjectSearch } from "./project-search";
import { Stats } from "./pages/stats";
import { ProjectFilterColumn } from "./project-filter-card";
import { ProjectFilterDisclosureCard } from "./project-filter-disclosure";
import type { Project, ProjectsState } from "./project-list";

const PROJECTS: Project[] = ["alpha", "bravo"].map((name) => ({
  repository: `alvintoh/${name}`,
  linear_project: "P",
  added_at: "2026-10-01T00:00:00Z",
  paused: false,
  reach: { status: "reachable" },
  snapshot: null,
  queue: { in_flight: 0, held: 0 },
}));

const STATE: ProjectsState = {
  status: "ready",
  total: PROJECTS.length,
  projects: PROJECTS,
  readAt: 0,
  stale: false,
};

function classesOf(html: string, match: RegExp): string[] {
  const found = html.match(match)?.[1];
  if (found === undefined) {
    throw new Error(`no element matched ${String(match)}`);
  }
  return found.split(" ");
}

function stickySection(html: string): string[] {
  const sections = [...html.matchAll(/<section[^>]*class="([^"]*)"/g)].map((m) =>
    (m[1] ?? "").split(" "),
  );
  const sticky = sections.find((classes) => classes.includes("@[51.25rem]:sticky"));
  if (sticky === undefined) {
    throw new Error("the page draws no sticky section");
  }
  return sticky;
}

async function statsPage(): Promise<string> {
  const root = createRootRoute();
  const stats = createRoute({
    getParentRoute: () => root,
    path: "/stats",
    validateSearch: validateProjectSearch,
    component: Stats,
  });
  const router = createRouter({
    routeTree: root.addChildren([stats]),
    history: createMemoryHistory({ initialEntries: ["/stats"] }),
  });
  await router.load();
  return renderToString(<RouterProvider router={router} />);
}

function column(captionAbove = false, known?: Project, rowSpan?: 1 | 2 | 3): string {
  return renderToStaticMarkup(
    <ProjectFilterColumn
      state={STATE}
      retry={() => {}}
      known={known}
      onChoose={() => {}}
      captionAbove={captionAbove}
      rowSpan={rowSpan}
    />,
  );
}

describe("the desktop project filter column", () => {
  it("sticks at the top of the viewport from the split width, on both card forms", () => {
    for (const html of [column(), column(true)]) {
      const classes = classesOf(html, /<section[^>]*class="([^"]*)"/);
      expect(classes).toContain("@[51.25rem]:sticky");
      expect(classes).toContain("@[51.25rem]:top-0");
      expect(classes).toContain("@[51.25rem]:self-start");
      expect(classes).not.toContain("sticky");
      expect(classes).not.toContain("top-0");
    }
  });

  it("spans rows only when the page asks for them, independent of its caption placement", () => {
    const normal = classesOf(column(), /<section[^>]*class="([^"]*)"/);
    expect(normal).not.toContain("@[51.25rem]:row-span-2");
    expect(normal).not.toContain("@[51.25rem]:row-span-3");
    const above = classesOf(column(true), /<section[^>]*class="([^"]*)"/);
    expect(above).not.toContain("@[51.25rem]:row-span-2");
    expect(above).not.toContain("@[51.25rem]:row-span-3");
    const spanning = classesOf(column(false, undefined, 3), /<section[^>]*class="([^"]*)"/);
    expect(spanning).toContain("@[51.25rem]:row-span-3");
    expect(spanning).toContain("card-frame");
  });

  it("keeps the radios open so choosing a project takes one click", () => {
    const html = column(false, PROJECTS[1]);
    expect(html).toContain('role="radiogroup"');
    expect(html).toContain("All projects");
    expect(html).toContain(">bravo</span>");
    expect(html.match(/aria-checked="true"/g)).toHaveLength(1);
  });
});

describe("the Statistics page's filter column", () => {
  it("sticks across the cards and cache table rows", async () => {
    const classes = stickySection(await statsPage());
    expect(classes).toContain("@[51.25rem]:top-0");
    expect(classes).toContain("@[51.25rem]:col-start-2");
    expect(classes).toContain("@[51.25rem]:self-start");
    expect(classes).toContain("@[51.25rem]:row-span-2");
  });
});

describe("the phone's filter disclosure", () => {
  it("stays unpositioned while the closed card reads Project and All projects", () => {
    const html = renderToStaticMarkup(
      <ProjectFilterDisclosureCard
        state={STATE}
        retry={() => {}}
        known={undefined}
        onChoose={() => {}}
        open={false}
        listId="list"
        onToggle={() => {}}
        onClose={() => {}}
      />,
    );
    const classes = classesOf(html, /<div class="([^"]*)"/);
    expect(classes).toContain("card-frame");
    expect(classes).not.toContain("sticky");
    expect(classes).not.toContain("top-0");
    expect(html).toContain('aria-expanded="false"');
    expect(html).toContain(">All projects</span>");
  });
});
