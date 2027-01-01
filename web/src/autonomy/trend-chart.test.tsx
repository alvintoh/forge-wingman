import { describe, expect, it, mock } from "bun:test";
import { renderToStaticMarkup } from "react-dom/server";
import autonomy from "../../fixtures/autonomy.json";
import { buildAxis, trendSlots } from "./axis";
import { textWidth } from "./format";
import { isRewrite } from "./guard";
import type { ByModel as ByModelView, Group, OpenPR, ReviewOthers, RewriteView } from "./types";

// The chart is measured by its card, so a test sets the width it draws at.
let mockWidth = 1280;
mock.module("./use-width", () => ({
  useWidth: () => ({ ref: { current: null }, width: mockWidth }),
}));
// Static import cannot work: the mock must be installed before trend-chart loads use-width.
const { PointCard, TrendCard, TrendPlot } = await import("./trend-chart");
const { RewriteSection } = await import("./rewrite-section");
const { ByModel } = await import("./by-model");

if (!isRewrite(autonomy.rewrite)) {
  throw new Error("the Autonomy fixture no longer matches the endpoint's shape");
}
const rewrite: RewriteView = autonomy.rewrite;
const latest = rewrite.series[rewrite.series.length - 1];

function chart(
  open: OpenPR[],
  repo: string | null = null,
  width = 1280,
  series = rewrite.series,
): string {
  mockWidth = width;
  return renderToStaticMarkup(
    <TrendCard
      series={series}
      prs={rewrite.prs}
      open={open}
      repo={repo}
      bar={0.2}
      window={30}
      aside="all repositories"
    />,
  );
}

function only(results: string, marker: string): string[] {
  return results.match(new RegExp(marker, "g")) ?? [];
}

function stripOf(markup: string): string {
  const marker = markup.indexOf('data-chart="strip"');
  return markup.slice(markup.lastIndexOf("<svg", marker));
}

const openWords = `Open, not in the rate: #178, 18.0% so far; #179, 0.0% so far.`;

describe("how this is measured", () => {
  const markup = renderToStaticMarkup(
    <TrendCard
      series={rewrite.series}
      prs={rewrite.prs}
      bar={0.2}
      window={30}
      aside="all repositories"
    />,
  );

  it("says both counts are totalled over the window, so a larger PR weighs more", () => {
    expect(markup).toContain(
      "The rewrite rate is the lines changed by anyone other than the runner after it opened a PR, over the lines the runner wrote. Both are totalled over the last 30 merged PRs, so a larger PR weighs more. Every merged runner PR counts, including one that merged itself, which usually has 0 owner lines. It measures human effort, not code quality.",
    );
    expect(markup).not.toContain("pooled over the last 30 merged PRs");
  });

  it("titles the chart with its trailing window, shorter on a narrow chart", () => {
    expect(chart([], null, 1280)).toContain("trailing 30 rewrite rate, after each merged PR");
    expect(chart([], null, 440)).toContain("trailing 30, after each PR");
  });
});

describe("the open PRs", () => {
  for (const width of [1280, 440]) {
    it(`draws a ring, its slot labels and the key at ${width}`, () => {
      const markup = chart(rewrite.open, null, width);
      expect(only(markup, 'data-mark="open-dot"')).toHaveLength(2);
      expect(only(markup, 'data-mark="open-label"')).toHaveLength(1);
      expect(only(markup, 'data-mark="so-far"')).toHaveLength(1);
      expect(only(markup, 'data-mark="open-key"')).toHaveLength(1);
      expect(markup).toContain("open PR: its own rate so far, not in the trailing 30");
      expect(markup).toContain(openWords);
    });
  }

  it("names the open PRs in the text alternative after the latest rate", () => {
    expect(chart(rewrite.open)).toContain(
      `Rolling rewrite rate after each of the last ${rewrite.series.length} merged PRs, latest 12.2%. ${openWords} The Data section lists every figure.`,
    );
  });

  it("draws no ring and no labels for a read with no open PR", () => {
    const markup = chart([]);
    expect(only(markup, 'data-mark="open-dot"')).toHaveLength(0);
    expect(only(markup, 'data-mark="open-label"')).toHaveLength(0);
    expect(only(markup, 'data-mark="so-far"')).toHaveLength(0);
    expect(only(markup, 'data-mark="open-key"')).toHaveLength(0);
    expect(markup).not.toContain("open PR: its own rate so far, not in the trailing 30");
    expect(markup).toContain(
      `Rolling rewrite rate after each of the last ${rewrite.series.length} merged PRs, latest ${latest?.rate}. The Data section lists every figure.`,
    );
  });

  it("leaves the per-PR strip unchanged with open PRs present", () => {
    expect(stripOf(chart(rewrite.open))).toBe(stripOf(chart([])));
  });

  it("leaves the tiles unchanged with open PRs present", () => {
    const tilesOf = (markup: string) =>
      [...markup.matchAll(/<li[^>]*data-tile="[^"]*"[\s\S]*?<\/li>/g)].map((match) => match[0]);
    mockWidth = 1280;
    const withOpen = renderToStaticMarkup(
      <RewriteSection rewrite={rewrite} scope={null} busy={false} />,
    );
    const without = renderToStaticMarkup(
      <RewriteSection rewrite={{ ...rewrite, open: [] }} scope={null} busy={false} />,
    );
    expect(tilesOf(withOpen)).toHaveLength(3);
    expect(tilesOf(withOpen)).toEqual(tilesOf(without));
  });

  it("draws nothing open when there is no trend to draw", () => {
    const markup = chart(rewrite.open, null, 1280, []);
    expect(markup).toContain("The trend starts once thirty PRs are measured.");
    expect(only(markup, 'data-mark="open-dot"')).toHaveLength(0);
    expect(only(markup, 'data-mark="open-label"')).toHaveLength(0);
    expect(only(markup, 'data-mark="open-key"')).toHaveLength(0);
    expect(markup).not.toContain("Open, not in the rate");
    expect(markup).toBe(chart([], null, 1280, []));
  });

  it("draws only the picked repository's rings and name", () => {
    const markup = chart(rewrite.open, "acme/widgets");
    expect(only(markup, 'data-mark="open-dot"')).toHaveLength(1);
    expect(markup).toContain('data-pr="178"');
    expect(markup).not.toContain('data-pr="179"');
    expect(markup).toContain("Open, not in the rate: #178, 18.0% so far.");
    expect(markup).not.toContain("#179");
  });

  it("does not name an open PR already drawn as merged", () => {
    const merged = rewrite.series[0];
    const duplicate: OpenPR = {
      ...rewrite.open[0]!,
      repo: merged?.repo ?? "",
      pr: merged?.pr ?? 0,
    };
    const markup = chart([duplicate]);
    expect(only(markup, 'data-mark="open-dot"')).toHaveLength(0);
    expect(only(markup, 'data-mark="open-label"')).toHaveLength(0);
    expect(markup).not.toContain("Open, not in the rate");
    expect(only(markup, 'data-mark="trend-dot"')).toHaveLength(rewrite.series.length);
  });

  it("keeps a slot but draws no ring for an open PR it cannot plot", () => {
    const unplottable: OpenPR[] = [
      {
        repo: "acme/widgets",
        pr: 180,
        url: "https://github.com/acme/widgets/pull/180",
        title: "an open PR with no agent lines",
        opened_at: "2026-03-04T09:00:00Z",
        agent_lines: 0,
        owner_lines: 12,
        rate: "no agent lines",
        rate_value: null,
      },
      {
        repo: "acme/widgets",
        pr: 181,
        url: "https://github.com/acme/widgets/pull/181",
        title: "an open PR above the cap",
        opened_at: "2026-03-05T09:00:00Z",
        agent_lines: 500,
        owner_lines: 400,
        rate: "80.0%",
        rate_value: 0.8,
      },
      {
        repo: "acme/widgets",
        pr: 182,
        url: "https://github.com/acme/widgets/pull/182",
        title: "an open PR with an unmeasured commit",
        opened_at: "2026-03-06T09:00:00Z",
        agent_lines: 300,
        owner_lines: 20,
        rate: "unmeasured commit",
        rate_value: null,
      },
      {
        repo: "acme/widgets",
        pr: 183,
        url: "https://github.com/acme/widgets/pull/183",
        title: "an open PR with a zero rate and no agent lines",
        opened_at: "2026-03-07T09:00:00Z",
        agent_lines: 0,
        owner_lines: 0,
        rate: "0.0%",
        rate_value: 0,
      },
    ];
    const markup = chart(unplottable);
    expect(only(markup, 'data-mark="open-dot"')).toHaveLength(0);
    expect(only(markup, 'data-mark="open-key"')).toHaveLength(0);
    expect(markup).not.toContain("open PR: its own rate so far, not in the trailing 30");
    expect(only(markup, 'data-mark="open-label"')).toHaveLength(1);
    expect(markup).toContain(
      "Open, not in the rate: #180, no agent lines so far; #181, 80.0% so far; #182, unmeasured commit so far; #183, 0.0% so far.",
    );
  });

  it("keeps the merged series off the open slots", () => {
    const markup = chart(rewrite.open);
    expect(only(markup, 'data-mark="trend-dot"')).toHaveLength(rewrite.series.length);
    const paths = [...markup.matchAll(/<path d="([^"]+)"/g)].map((match) => match[1] ?? "");
    const rings = [...markup.matchAll(/<circle cx="([\d.]+)"[^>]*data-mark="open-dot"/g)].map(
      (match) => Number(match[1]),
    );
    expect(paths.length).toBeGreaterThan(0);
    expect(rings).toHaveLength(2);
    for (const path of paths) {
      const xs = path
        .split(/[ML]/)
        .filter((segment) => segment.trim() !== "")
        .map((segment) => Number(segment.trim().split(" ")[0]));
      expect(Math.max(...xs)).toBeLessThan(Math.min(...rings));
    }
  });

  it("keeps the open label inside the chart's right edge", () => {
    const markup = chart(rewrite.open.slice(0, 1), null, 440);
    const width = Number(markup.match(/<svg width="([\d.]+)"[^>]*data-chart="trend"/)?.[1]);
    const x = Number(markup.match(/<text x="([\d.]+)"[^>]*data-mark="open-label"/)?.[1]);
    expect(x + textWidth("so far", 11) / 2).toBeLessThanOrEqual(width);
  });

  it("drops a date label that would touch the open label", () => {
    const withOpen = chart(rewrite.open, null, 360);
    const without = chart([], null, 360);
    expect(only(withOpen, 'data-mark="date"').length).toBeLessThan(
      only(without, 'data-mark="date"').length,
    );
  });

  it("draws no ring for an axis slot with no open PR behind it", () => {
    const axis = buildAxis(trendSlots(rewrite.series, rewrite.prs, rewrite.open), {
      width: 1278,
      padx: 26,
      gutter: 168,
    });
    const markup = renderToStaticMarkup(
      <TrendPlot
        axis={axis}
        width={1278}
        series={rewrite.series}
        open={[]}
        bar={0.2}
        height={300}
        window={30}
        dates
        sample={false}
        label="trend"
      />,
    );
    expect(only(markup, 'data-mark="open-dot"')).toHaveLength(0);
  });

  it("scopes the rings by the repository the section is drawn for", () => {
    const markup = renderToStaticMarkup(
      <RewriteSection
        rewrite={rewrite}
        scope={{ repository: "acme/widgets", name: "widgets", measured: 6, total: 12 }}
        busy={false}
      />,
    );
    expect(only(markup, 'data-mark="open-dot"')).toHaveLength(1);
    expect(markup).toContain('data-pr="178"');
    expect(markup).not.toContain("#179");
  });
});

describe("a merge point's card", () => {
  const point = {
    repo: "acme/widgets",
    pr: 482,
    merged_at: "2026-12-07T15:00:00Z",
    rate: "14.0%",
    rate_value: 0.14,
  };

  function card(cx: number): string {
    return renderToStaticMarkup(
      <PointCard point={point} window={30} cx={cx} cy={150} x0={34} x1={400} top={8} base={308} />,
    );
  }

  it("names the PR, the day it merged and its rate over the trailing window", () => {
    const markup = card(200);
    expect(markup).toContain("PR #482");
    expect(markup).toContain("12-07");
    expect(markup).toContain("Rewrite rate 14.0% over its last 30 merged PRs");
  });

  it("stays inside the plot at either edge", () => {
    for (const cx of [0, 34, 200, 400, 420]) {
      const markup = card(cx);
      const x = Number(/<rect x="([\d.]+)"/.exec(markup)?.[1]);
      const width = Number(/<rect[^>]*width="([\d.]+)"/.exec(markup)?.[1]);
      expect(x).toBeGreaterThanOrEqual(34);
      expect(x + width).toBeLessThanOrEqual(400.0005);
    }
  });

  it("opens from one hit target per merged point, and none on an open PR", () => {
    const markup = chart(rewrite.open);
    expect(only(markup, 'data-mark="point-hit"')).toHaveLength(rewrite.series.length);
    expect(markup).not.toContain('data-mark="point-card"');
  });

  it("gives the series one tab stop, on its first point, and the rest a key away", () => {
    const markup = chart(rewrite.open);
    expect(only(markup, 'tabindex="0"')).toHaveLength(1);
    expect(only(markup, 'tabindex="-1"')).toHaveLength(rewrite.series.length - 1);
  });
});

const OTHER_MODELS: ReviewOthers = {
  areas: [
    { name: "data", model: "claude-haiku-5-5" },
    { name: "infra", model: "claude-haiku-5-5" },
    { name: "cloud", model: "claude-haiku-5-5" },
    { name: "security", model: "claude-haiku-5-5" },
  ],
  fix_review: "claude-haiku-5-5",
};

function groupOf(): Group {
  return {
    prs: 14,
    rate: "50.0%",
    rate_value: 0.5,
    median: "40.0%",
    median_value: 0.4,
    p90: "60.0%",
    p90_value: 0.6,
    agent_lines: 6000,
    owner_lines: 3000,
    review_found_lines: 2000,
    owner_change_lines: 700,
    unlabelled_lines: 300,
    no_agent_lines_prs: 0,
    no_agent_owner_lines: 0,
  };
}

function byModelOf(review_others?: ReviewOthers): ByModelView {
  const row = { ...groupOf(), model: "muse-ember-1.1" };
  return {
    plan: [row],
    build: [row],
    review: [row],
    ...(review_others === undefined ? {} : { review_others }),
  };
}

function renderByModel(view: ByModelView): string {
  mockWidth = 1280;
  return renderToStaticMarkup(<ByModel byModel={view} />).replaceAll("<!-- -->", "");
}

describe("the by-model Review card", () => {
  it("names the models that also review, under the Review card alone", () => {
    const markup = renderByModel(byModelOf(OTHER_MODELS));
    const line =
      "Main reviewer only. Claude Haiku 5.5 also reviews each build once, and checks data, infrastructure, cloud and security changes.";
    expect(markup).toContain(line);
    expect(markup.split(line)).toHaveLength(2);
    const lineAt = markup.indexOf(line);
    expect(lineAt).toBeGreaterThan(markup.indexOf('data-stage="review"'));
    expect(lineAt).toBeLessThan(markup.indexOf("Each bar is the model"));
    const empty = renderByModel({ ...byModelOf(OTHER_MODELS), review: [] });
    expect(empty).not.toContain("Main reviewer only");
  });

  it("names each model with what it does when they differ", () => {
    const markup = renderByModel(byModelOf({ ...OTHER_MODELS, fix_review: "deepseek-v4.1-flash" }));
    expect(markup).toContain(
      "Main reviewer only. DeepSeek V4.1 Flash also reviews each build once, and Claude Haiku 5.5 checks data, infrastructure, cloud and security changes.",
    );
    const areas = [
      { name: "data", model: "claude-haiku-5-5" },
      { name: "infra", model: "glm-5-4" },
    ];
    expect(renderByModel(byModelOf({ areas, fix_review: "deepseek-v4.1-flash" }))).toContain(
      "DeepSeek V4.1 Flash also reviews each build once; Claude Haiku 5.5 checks data changes; and GLM 5.4 checks infrastructure changes.",
    );
    expect(renderByModel(byModelOf({ areas: [], fix_review: "" }))).not.toContain(
      "Main reviewer only",
    );
  });

  it("draws the card as today with no line from an older server", () => {
    const markup = renderByModel(byModelOf());
    expect(markup).toContain('data-stage="review"');
    expect(markup).not.toContain("Main reviewer only");
  });

  it("uses the muted caption style and wraps the line", () => {
    const markup = renderByModel(byModelOf(OTHER_MODELS));
    const line = /<p class="([^"]*)"[^>]*>Main reviewer only\./.exec(markup)?.[1].split(" ") ?? [];
    expect(line).toContain("text-cap");
    expect(line).toContain("text-muted");
    expect(line).toContain("break-words");
  });
});
