import { describe, expect, it, mock } from "bun:test";
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from "@tanstack/react-router";
import { renderToString } from "react-dom/server";
import { validateProjectSearch } from "../project-search";
import * as projectList from "../project-list";
import type { Project, ProjectsRead } from "../project-list";
import * as readHook from "../stats/use-read";
import autonomyFixture from "../../fixtures/autonomy@acme-widgets.json";
import noTouchFixture from "../../fixtures/no-touch@acme-widgets.json";
import runHistoryFixture from "../../fixtures/run-history@acme-widgets.json";
import runSuccessFixture from "../../fixtures/run-success@acme-widgets.json";

const realUseProjects = projectList.useProjects;
const realUseRead = readHook.useRead;

// listing, when set, is the project list the page is handed in place of its own read.
let listing: ProjectsRead | null = null;
// served answers a read of a url it holds with that body, as the endpoint would have.
let served: ReadonlyMap<string, unknown> = new Map();
// requested records each url the page's cards asked for.
let requested: string[] = [];

const LISTED_PROJECT: Project = {
  repository: "acme/widgets",
  linear_project: "Widgets",
  added_at: "2026-01-20T10:00:00Z",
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

mock.module("../project-list", () => ({
  ...projectList,
  useProjects: () => listing ?? realUseProjects(),
}));

mock.module("../stats/use-read", () => ({
  ...readHook,
  useRead: <T,>(url: string | null, guard: (body: unknown) => body is T, token: string) => {
    if (url !== null) {
      requested.push(url);
    }
    const body = url === null ? undefined : served.get(url);
    if (url !== null && body !== undefined && guard(body)) {
      return { status: "ready" as const, body, url, reload: () => {} };
    }
    return realUseRead(url, guard, token);
  },
}));

// bun does not hoist mock.module, so the screen is imported once these are in place.
const { Stats } = await import("./stats");

async function statsPage(entry = "/stats"): Promise<string> {
  const root = createRootRoute();
  const stats = createRoute({
    getParentRoute: () => root,
    path: "/stats",
    validateSearch: validateProjectSearch,
    component: Stats,
  });
  const router = createRouter({
    routeTree: root.addChildren([stats]),
    history: createMemoryHistory({ initialEntries: [entry] }),
  });
  await router.load();
  return renderToString(<RouterProvider router={router} />);
}

describe("the Statistics page", () => {
  it("opens with the project filter as a disclosure above every card, hidden from the split width", async () => {
    const html = await statsPage();
    const toggle = html.match(/<div class="([^"]*)"><button type="button" aria-expanded="false"/);
    expect(toggle?.[1].split(" ")).toEqual(expect.arrayContaining(["mt-4", "@[51.25rem]:hidden"]));
    expect(html.indexOf(">Project</span>")).toBeGreaterThan(-1);
    expect(html.indexOf(">Project</span>")).toBeLessThan(
      html.indexOf('aria-labelledby="run-success-title"'),
    );
  });

  it("draws the run history once, as the last section of the Run success card above the No-touch merges card", async () => {
    const html = await statsPage();
    const at = (id: string) => html.indexOf(`aria-labelledby="${id}"`);
    const between = html.slice(at("run-history-title"), at("no-touch-title"));
    expect(html.match(/aria-labelledby="run-history-title"/g)).toHaveLength(1);
    expect(at("run-history-title")).toBeGreaterThan(at("run-success-title"));
    expect(between.match(/<\/section>/g)).toHaveLength(2);
  });

  it("draws the No-touch merges card between the Run success and Rewrite rate cards", async () => {
    const html = await statsPage();
    const at = (id: string) => html.indexOf(`aria-labelledby="${id}"`);
    expect(at("no-touch-title")).toBeGreaterThan(at("run-success-title"));
    expect(at("no-touch-title")).toBeLessThan(at("rewrite-rate-title"));
  });

  it("stacks the two cards 8px apart and 16px apart beside the filter column", async () => {
    const html = await statsPage();
    const column = html.match(/<div class="([^"]*)"><section aria-labelledby="run-success-title"/);
    expect(column?.[1].split(" ")).toContain("gap-y-2");
    expect(column?.[1].split(" ")).toContain("@[51.25rem]:gap-y-4");
  });

  it("draws the Concurrency card third in the column, under the Rewrite rate card", async () => {
    const html = await statsPage();
    const at = (id: string) => html.indexOf(`aria-labelledby="${id}"`);
    expect(at("concurrency-title")).toBeGreaterThan(at("rewrite-rate-title"));
    expect(at("concurrency-title")).toBeLessThan(html.indexOf(">projects</h2>"));
  });

  it("gives the No-touch merges, Rewrite rate and Concurrency cards the Run success card's phone margin", async () => {
    const html = await statsPage();
    for (const id of [
      "run-success-title",
      "no-touch-title",
      "rewrite-rate-title",
      "concurrency-title",
    ]) {
      const card = html.match(new RegExp(`<section aria-labelledby="${id}"[^>]*class="([^"]*)"`));
      expect(card?.[1].split(" ")).toContain("max-sm:-mx-2.5");
    }
  });

  it("shows only the project's own cards while a project is chosen", async () => {
    const html = await statsPage("/stats?project=acme%2Fwidgets");
    expect(html).not.toContain("all-projects-title");
    expect(html).not.toContain("concurrency-title");
    expect(html).not.toContain('id="stats-project"');
    const at = (id: string) => html.indexOf(`aria-labelledby="${id}"`);
    const order = ["run-success-title", "no-touch-title", "rewrite-rate-title"].map(at);
    expect(order.every((position) => position >= 0)).toBe(true);
    expect([...order].sort((a, b) => a - b)).toEqual(order);
  });

  it("reads the chosen project's own figures for every card", async () => {
    const scoped = (path: string) => `${path}?repo=acme%2Fwidgets`;
    listing = LISTED;
    served = new Map<string, unknown>([
      [scoped("/api/run-success"), runSuccessFixture],
      [scoped("/api/run-history"), runHistoryFixture],
      [scoped("/api/no-touch"), noTouchFixture],
      [scoped("/api/autonomy"), autonomyFixture],
    ]);
    requested = [];
    try {
      const html = await statsPage("/stats?project=acme%2Fwidgets");
      expect([...requested].sort()).toEqual([
        scoped("/api/autonomy"),
        scoped("/api/no-touch"),
        scoped("/api/run-history"),
        scoped("/api/run-success"),
      ]);
      expect(html).toContain("80%");
      expect(html).toContain("83%");
      expect(html).toContain("8.9%");
    } finally {
      listing = null;
      served = new Map();
      requested = [];
    }
  });

  it("draws no summary and no project label with every project chosen", async () => {
    const html = await statsPage();
    expect(html).not.toContain("all projects");
    expect(html).not.toContain('id="stats-project"');
  });
});
