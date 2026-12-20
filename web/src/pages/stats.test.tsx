import { describe, expect, it } from "bun:test";
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from "@tanstack/react-router";
import { renderToString } from "react-dom/server";
import { validateProjectSearch } from "../project-search";
import { Stats } from "./stats";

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

  it("reads every project first while a project is chosen: the summary and concurrency, then the project's cards", async () => {
    const html = await statsPage("/stats?project=acme%2Fwidgets");
    const order = [
      "all-projects-title",
      "concurrency-title",
      "stats-project",
      "run-success-title",
      "no-touch-title",
      "rewrite-rate-title",
    ].map((id) => html.indexOf(`aria-labelledby="${id}"`));
    expect(order.every((at) => at >= 0)).toBe(true);
    expect([...order].sort((a, b) => a - b)).toEqual(order);
    expect(html).toMatch(/<h2 id="stats-project"[^>]*>widgets<\/h2>/);
  });

  it("draws no summary and no project label with every project chosen", async () => {
    const html = await statsPage();
    expect(html).not.toContain("all projects");
    expect(html).not.toContain('id="stats-project"');
  });
});
