import { describe, expect, it } from "bun:test";
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from "@tanstack/react-router";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import autonomy from "../../fixtures/autonomy.json";
import { isAutonomy } from "../autonomy/guard";
import type { ModelRow } from "../autonomy/types";
import { RewriteRateView } from "./rewrite-rate";
import type { StatsAutonomy } from "./rewrite-line";

// scoped is the fixture as a chosen project's read answers it: its own rate and its own PRs.
function scoped(prs: unknown[] | null): StatsAutonomy {
  if (!isAutonomy(autonomy)) {
    throw new Error("the Autonomy fixture no longer matches the endpoint's shape");
  }
  return {
    ...autonomy,
    rewrite: prs === null ? autonomy.rewrite : { ...autonomy.rewrite, prs },
    repo_rate: { rate_value: "8.9%", window: 30, rate_reason: "on" },
  };
}

function drawScoped(body: StatsAutonomy, name: string): string {
  const url = "/api/autonomy?repo=acme%2Fwidgets";
  return renderToStaticMarkup(
    createElement(RewriteRateView, { read: { status: "ready", body, url }, name }),
  );
}

describe("RewriteRateView", () => {
  it("draws the pooled rate with no scope line", () => {
    if (!isAutonomy(autonomy)) {
      throw new Error("the Autonomy fixture no longer matches the endpoint's shape");
    }
    const markup = renderToStaticMarkup(
      createElement(RewriteRateView, {
        read: { status: "ready", body: autonomy, url: "/api/autonomy" },
      }),
    );
    expect(markup).toContain(
      "Rewrite rate over the trailing 30 merged PRs is 12.2%; guideline 20%",
    );
    expect(markup).not.toContain("all projects");
  });

  it("draws a chosen project's own rate above the three phases' models", () => {
    const markup = drawScoped(scoped(null), "forge-wingman");
    expect(markup).toContain("Rewrite rate over the trailing 30 merged PRs is 8.9%; guideline 20%");
    expect(markup).not.toContain("12.2%; guideline");
    for (const phase of ["plan", "build", "review"]) {
      expect(markup).toContain(`>${phase}</h3>`);
    }
  });

  it("says a chosen project with no merged PR has none, with no key and no phase rows", () => {
    const markup = drawScoped(scoped([]), "parallax");
    expect(markup).toContain("No merged PR for parallax yet.");
    expect(markup).not.toContain("Median PR is");
    const seen = markup.replace(/<div aria-hidden="true" class="invisible">.*<\/div>/, "");
    expect(seen).not.toContain("</h3>");
  });

  it("keeps the loading phase slots, unseen, under a chosen project with no merged PR", () => {
    const markup = drawScoped(scoped([]), "parallax");
    expect(markup).toMatch(
      /<div aria-hidden="true" class="invisible"><div class="[^"]*\bborder-t\b/,
    );
  });

  it("holds no slots under a project's models or every project's", () => {
    expect(drawScoped(scoped(null), "forge-wingman")).not.toContain('class="invisible"');
    const pooled = renderToStaticMarkup(
      createElement(RewriteRateView, {
        read: { status: "ready", body: scoped(null), url: "/api/autonomy" },
      }),
    );
    expect(pooled).not.toContain('class="invisible"');
  });
});

// model is a build-phase row: its PRs and the median it served, over the fixture's first row.
function model(name: string, prs: number, median: number | null): ModelRow {
  if (!isAutonomy(autonomy)) {
    throw new Error("the Autonomy fixture no longer matches the endpoint's shape");
  }
  const base = autonomy.rewrite.by_model.build[0];
  return {
    ...base,
    model: name,
    prs,
    rate: median === null ? null : `${(median * 100).toFixed(1)}%`,
    rate_value: median,
    median: median === null ? null : `${(median * 100).toFixed(1)}%`,
    median_value: median,
  };
}

// withBuild draws the card with the build phase holding these models, inside a router that knows
// the Autonomy route the "more" link goes to.
async function withBuild(rows: ModelRow[], project: string | null): Promise<string> {
  if (!isAutonomy(autonomy)) {
    throw new Error("the Autonomy fixture no longer matches the endpoint's shape");
  }
  const body: StatsAutonomy = {
    ...autonomy,
    rewrite: { ...autonomy.rewrite, by_model: { ...autonomy.rewrite.by_model, build: rows } },
    repo_rate: { rate_value: "8.9%", window: 30, rate_reason: "on" },
  };
  const read = { status: "ready", body, url: "/api/autonomy" } as const;
  const root = createRootRoute({
    component: () => createElement(RewriteRateView, { read, name: "widgets", project }),
  });
  const autonomyRoute = createRoute({
    getParentRoute: () => root,
    path: "/autonomy",
    validateSearch: (search: Record<string, unknown>) => search,
  });
  const router = createRouter({
    routeTree: root.addChildren([autonomyRoute]),
    history: createMemoryHistory(),
  });
  await router.load();
  const markup = renderToStaticMarkup(createElement(RouterProvider, { router }));
  // Only the build phase's block: from its caption to the next one.
  return markup.slice(markup.indexOf(">build</h3>"), markup.indexOf(">review</h3>"));
}

describe("the top three models of a phase", () => {
  const four = [
    model("zeta", 10, 0.05),
    model("alpha", 10, 0.05),
    model("mid", 20, 0.25),
    model("low", 5, 0.05),
    model("unknown", 50, 0.05),
  ];

  it("lists the three most used, equal PRs by name, with no unknown model among them", async () => {
    const build = await withBuild(four, "acme/widgets");
    const order = ["Mid", "Alpha", "Zeta"].map((name) => build.indexOf(`>${name}</p>`));
    expect(order.every((at) => at > 0)).toBe(true);
    expect(order).toEqual([...order].sort((a, b) => a - b));
    expect(build).not.toContain(">Low</p>");
    expect(build).not.toContain("not recorded");
  });

  it("links the rest to Autonomy with the page's project, and draws no link for three or fewer", async () => {
    const build = await withBuild(four, "acme/widgets");
    expect(build).toContain("+1 more on Autonomy");
    expect(build).toContain('href="/autonomy?project=acme%2Fwidgets"');
    expect(build).toContain('aria-label="Show every build model on Autonomy"');
    expect(build).toContain("min-h-11");
    const three = await withBuild(four.slice(0, 3), "acme/widgets");
    expect(three).not.toContain("more on Autonomy");
  });

  it("links to Autonomy with no project when the page is not narrowed", async () => {
    const build = await withBuild(four, null);
    expect(build).toContain('href="/autonomy"');
  });

  it("gives only the first model the pooled line and the bar", async () => {
    const build = await withBuild(four, null);
    expect(build.match(/pooled /g)).toHaveLength(1);
    expect(build.match(/bg-track/g)).toHaveLength(1);
  });

  it("colours a median over the guideline with the words, and one within it in the accent", async () => {
    const build = await withBuild(four, null);
    expect(build.match(/above 20%/g)).toHaveLength(1);
    expect(build).toMatch(/text-defer[^>]*>25\.0%/);
    expect(build).toMatch(/text-accent[^>]*>5\.0%/);
    expect(build).toContain("bg-defer");
  });

  it("prints a compact model's PR count where its median is not shown", async () => {
    const few = { ...model("few", 3, null), agent_lines: 40 };
    const build = await withBuild([model("big", 30, 0.05), few], null);
    expect(build).toContain(">3 PRs</span>");
  });

  it("keeps one not recorded row for a phase with no recorded model", async () => {
    const build = await withBuild([model("unknown", 4, 0.05)], null);
    expect(build).toContain("not recorded");
    expect(build).not.toContain("more on Autonomy");
  });

  it("puts the words beside a compact model's figure, and none at exactly the guideline", async () => {
    const build = await withBuild(
      [model("big", 30, 0.05), model("hot", 20, 0.31), model("edge", 10, 0.2)],
      null,
    );
    expect(build.match(/above 20%/g)).toHaveLength(1);
    expect(build).toMatch(/above 20%<\/span><span class="[^"]*text-defer[^"]*">31\.0%/);
    expect(build).toMatch(/text-accent[^>]*>20\.0%/);
  });

  it("counts every model past the third in the link", async () => {
    const six = ["a", "b", "c", "d", "e", "f"].map((name, i) => model(name, 30 - i, 0.05));
    expect(await withBuild(six, null)).toContain("+3 more on Autonomy");
  });

  it("ranks equal PRs by the name a reader sees", async () => {
    const build = await withBuild(
      [
        model("big", 30, 0.05),
        model("muse-spark-1.3", 9, 0.05),
        model("deepseek-v4.1-flash", 9, 0.05),
      ],
      null,
    );
    expect(build.indexOf("DeepSeek V4.1 Flash")).toBeLessThan(build.indexOf("Muse Spark 1.3"));
  });
});
