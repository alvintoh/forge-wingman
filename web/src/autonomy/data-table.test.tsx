import { afterAll, afterEach, describe, expect, it, mock } from "bun:test";
import { renderToStaticMarkup } from "react-dom/server";
import { PAGER_WIDE_QUERY } from "../page-size";
import * as pageWindowModule from "../page-window";
import * as media from "../use-media";
import { DataSection } from "./data-table";
import type { PR, RewriteView, Tile } from "./types";

// A static render never pages, so a test that needs a later page names it here.
const realPageWindow = pageWindowModule.pageWindow;
let forcedPage: number | null = null;
mock.module("../page-window", () => ({
  pageWindow: (total: number, page: number, size: number) =>
    realPageWindow(total, forcedPage ?? page, size),
}));

const realUseMedia = media.useMedia;
let wide = false;
const queries: string[] = [];
mock.module("../use-media", () => ({
  ...media,
  useMedia: (query: string) => {
    queries.push(query);
    return wide ? true : realUseMedia(query);
  },
}));
afterEach(() => {
  forcedPage = null;
  wide = false;
  queries.length = 0;
});
afterAll(() => {
  mock.module("../use-media", () => media);
});

const pr: PR = {
  pr: 108,
  run: "run-2026-02-27-a",
  repo: "acme/widgets",
  size: "M",
  title: "Add the widget table",
  agent_lines: 520,
  owner_lines: 31,
  rate: "6.0%",
  rate_value: 0.06,
  merged_at: "2026-02-28T02:00:00Z",
  pr_url: "https://github.com/acme/widgets/pull/108",
  plan_model: "deepseek-v4-flash",
  build_model: "deepseek-v4-flash",
  review_model: "deepseek-v4-flash",
  trailing_10: null,
  trailing_10_value: null,
};

const earlier: PR = { ...pr, pr: 107, title: "Add the gadget table" };

const rewrite: RewriteView = {
  tiles: [],
  series: [],
  prs: [pr, earlier],
  open: [],
  by_size: [],
  by_model: { plan: [], build: [], review: [] },
  by_repo: [],
  bars: { guideline: 0.1 },
};

const markup = renderToStaticMarkup(<DataSection rewrite={rewrite} />).replaceAll("&#x27;", "'");
const table = /<table aria-labelledby="([^"]*)".*?<\/table>/s.exec(markup);
const head = /<thead.*<\/thead>/s.exec(table?.[0] ?? "")?.[0] ?? "";
const headRows = [...head.matchAll(/<tr.*?<\/tr>/gs)].map((m) => m[0]);
const headings = (row: string | undefined) =>
  [...(row ?? "").matchAll(/<th [^>]*>([^<]*)<\/th>/g)].map((m) => m[1]);

describe("the per-PR table", () => {
  it("is named by its caption, which reads Newest first", () => {
    const caption = new RegExp(`<p id="${table?.[1]}"[^>]*>([^<]*)</p>`).exec(markup);
    expect(caption?.[1]).toBe("Newest first");
    expect(markup).not.toContain("Per PR, newest first");
  });

  it("heads its second row with Title alone, and has no Plan, build, review header", () => {
    expect(headRows).toHaveLength(2);
    expect(headings(headRows[1])).toEqual(["Title"]);
    expect(headRows[1]?.match(/<t[dh] /g)).toHaveLength(1);
    expect(markup).not.toContain("Plan, build, review");
  });

  it("heads the trailing column with the thirty-PR window", () => {
    expect(headings(headRows[0])).toContain("Trailing 30");
  });

  it("lists the rows as given beside a title cell of five columns and a lane cell of three", () => {
    expect(markup.indexOf("#108")).toBeGreaterThan(-1);
    expect(markup.indexOf("#108")).toBeLessThan(markup.indexOf("#107"));
    expect(markup).not.toContain("<button");
    expect(markup).toContain('<td colSpan="5"');
    expect(markup).toContain('<td colSpan="3"');
    expect(headRows[1]).toContain('colSpan="5"');
  });

  it("keeps the lanes' own words on a row and the note under the pager", () => {
    expect(markup).toContain(">Plan</dt>");
    expect(markup).toContain(">Build</dt>");
    expect(markup).toContain(">Review</dt>");
    expect(markup).toContain(">Plan, build and review are the strip's lanes in words.</p>");
  });

  it("draws both PRs pagers under 768px and announces the page once", () => {
    const paged = render({ prs: twelve, tiles: [] });
    expect(paged.match(/<span class="sr-only">Previous page<\/span>/g)).toHaveLength(2);
    expect(paged.match(/Page 1 of 3/g)).toHaveLength(2);
    expect(paged.match(/role="status"/g)).toHaveLength(1);
    expect(paged).not.toContain('aria-current="page"');
    expect(queries.length).toBeGreaterThan(0);
    expect(queries.every((query) => query === PAGER_WIDE_QUERY)).toBe(true);
  });

  it("draws only the top PRs pager from 768px", () => {
    wide = true;
    const paged = render({ prs: twelve, tiles: [] });
    expect(paged.match(/<span class="sr-only">Previous page<\/span>/g)).toHaveLength(1);
    expect(paged).toContain('aria-label="Page 1"');
    expect(paged).not.toContain("Page 1 of 2");
    expect(queries.length).toBeGreaterThan(0);
    expect(queries.every((query) => query === PAGER_WIDE_QUERY)).toBe(true);
  });

  it("draws the wide table layout from 768px", () => {
    wide = true;
    const paged = render({ prs: twelve, tiles: [trailing] });
    expect(paged).toContain("mt-4 space-y-6");
    expect(paged).not.toContain("mt-4 space-y-5");
    expect(paged).not.toContain('<thead class="sr-only">');
    expect(paged).not.toContain('<tbody class="block">');
    expect(paged).toContain("text-left font-normal py-2 pr-4");
    expect(paged).not.toContain("text-left font-normal block py-1 pr-4 col-span-2");
    expect(paged).not.toContain("before:content-[attr(data-label)]");
    expect(paged).toContain("mt-2 w-full text-label ");
    expect(paged).toContain("pr-4 align-baseline last:pr-0");
    expect(paged).toContain("wrap-anywhere pr-4 pb-2 align-top leading-[17px]");
    expect(paged).toContain("pb-2 align-top");
    expect(paged).not.toContain("order-1 col-span-2");
    expect(paged).toContain("flex gap-x-2 text-cap leading-4");
    expect(paged).toContain("shrink-0 text-ink2 w-[46px]");
    expect(paged).not.toContain("shrink-0 text-ink2 w-auto text-cap");
    expect(paged).toMatch(/class="border-b-2 border-b-ink2\s*"/);
    expect(paged).not.toContain("border-b-2 border-b-ink2 grid");
    expect(paged).toContain("text-left font-semibold text-ink pr-4 align-baseline");
    expect(paged).not.toContain("text-left font-semibold text-ink col-span-2 text-body");
    expect(paged).not.toContain('<td class="hidden"></td>');
  });
});

// Twelve PRs whose own lines sum to neither of the tile's figures, so a pinned row
// added up from the rows on screen cannot match it.
const twelve: PR[] = Array.from({ length: 12 }, (_, i) => ({
  ...pr,
  pr: 200 - i,
  pr_url: `https://github.com/acme/widgets/pull/${200 - i}`,
}));
const trailing: Tile = {
  prs: twelve.slice(0, 10).map((p) => p.pr),
  asked: 30,
  agent_lines: 5879,
  owner_lines: 719,
  rate: "no rate",
  rate_value: null,
  previous_rate_value: 0.141,
  trend: "down",
};
const lastFive: Tile = {
  ...trailing,
  asked: 5,
  agent_lines: 6002,
  owner_lines: 2293,
  rate: "12.3%",
  rate_value: 0.1228,
};
const noLines: Tile = {
  ...trailing,
  asked: 1,
  agent_lines: 0,
  owner_lines: 40,
  rate: "no agent lines",
};

function render(view: Partial<RewriteView>) {
  return renderToStaticMarkup(<DataSection rewrite={{ ...rewrite, ...view }} />);
}

function pinnedBody(markup: string) {
  return /<table aria-labelledby=.*?(<\/thead><tbody[^>]*>.*?<\/tbody>)/s.exec(markup)?.[1] ?? "";
}

describe("the pinned trailing row", () => {
  forcedPage = 1;
  const pageTwo = render({ prs: twelve, tiles: [trailing, lastFive, noLines] });
  forcedPage = null;
  const pinned = pinnedBody(pageTwo);

  it("leads the PRs on a later page with the trailing tile's figures", () => {
    expect(pinned).toContain(">Last 10 PRs</span></th>");
    expect(pinned).toContain(">5,879</span>");
    expect(pinned).toContain(">719</span>");
    expect(pinned).toContain("no rate");
    expect(pinned).not.toContain("#19");
    expect(pageTwo).toContain("#195");
    expect(pageTwo).not.toContain(">#200<");
  });

  it("sets its label and line figures heavier than a row's, over a darker rule", () => {
    expect(pinned).toMatch(/<th[^>]*class="[^"]*font-semibold[^"]*"[^>]*><span[^>]*>Last 10 PRs</);
    expect(pinned).toContain('<span class="font-mono font-semibold">5,879</span>');
    expect(pinned).toContain('<span class="font-mono font-semibold">719</span>');
    expect(pinned).toContain('<span class="font-semibold">no rate</span>');
    expect(pageTwo).toContain('<span class="font-mono">520</span>');
    expect(pinned).toMatch(/^<\/thead><tbody class="[^"]*border-b-2 border-b-ink2/);
  });

  it("counts the PRs of a window shorter than its own, in its label and its note", () => {
    const short = render({ prs: twelve, tiles: [{ ...trailing, prs: [200, 199, 198] }] });
    expect(pinnedBody(short)).toContain(">Last 3 PRs</span></th>");
    expect(short).toContain(
      "Last 3 PRs totals the three newest PRs on every page; its rate is the Trailing 30 on the tile.",
    );
    expect(short).not.toContain("ten newest");
  });

  it("is left out, with its note, while the trailing window has no PRs", () => {
    const empty = render({ prs: twelve, tiles: [{ ...trailing, prs: [] }] });
    expect(empty).not.toContain("Last 0");
    expect(empty).not.toContain("totals the");
    expect(empty).toContain("#200");
  });

  it("is red above the guideline only once its window is full, as the tile is", () => {
    const fullTile = {
      ...trailing,
      prs: Array.from({ length: 30 }, (_, i) => 200 - i),
      rate: "12.2%",
      rate_value: 0.122,
    };
    const full = pinnedBody(render({ prs: twelve, tiles: [fullTile] }));
    expect(full).toContain("text-stop");
    expect(full).toContain("(above 10%)");
    const short = pinnedBody(
      render({ prs: twelve, tiles: [{ ...trailing, prs: [200, 199, 198] }] }),
    );
    expect(short).toContain("no rate");
    expect(short).not.toContain("text-stop");
    expect(short).not.toContain("above");
  });

  it("is named in the table's notes, which leave it out with no tile to pin", () => {
    const note =
      "Last 10 PRs totals the ten newest PRs on every page; its rate is the Trailing 30 on the tile.";
    expect(pageTwo).toContain(note);
    expect(markup).not.toContain(note);
    expect(markup).not.toContain("Last 10 PRs");
  });
});

describe("the trend arrows in words", () => {
  const view = render({ prs: twelve, tiles: [trailing, lastFive, noLines] });
  const cells = [...view.matchAll(/data-label="Trend arrow, in words"[^>]*><span>([^<]*)</g)].map(
    (m) => m[1],
  );

  it("carry each tile's trend and lines, and no lines for a window with none", () => {
    expect(cells).toEqual([
      "down from 14.1%, 719 of 5,879 agent lines",
      "down from 14.1%, 2,293 of 6,002 agent lines",
      "down from 14.1%",
    ]);
  });
});
