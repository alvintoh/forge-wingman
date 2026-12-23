import { afterAll, afterEach, describe, expect, it, mock } from "bun:test";
import { readFileSync } from "node:fs";
import { renderToStaticMarkup } from "react-dom/server";
import * as media from "../use-media";
import { texts } from "./html-text";
import { planOf, pricedModel, viewOf } from "./sample";
import { RequestsCard, RequestsCards } from "./requests-card";
import type { PlansView, Tokens } from "./view";

const realUseMedia = media.useMedia;
let wide = false;
mock.module("../use-media", () => ({
  ...media,
  useMedia: (query: string) => (wide ? true : realUseMedia(query)),
}));
afterEach(() => {
  wide = false;
});
afterAll(() => {
  mock.module("../use-media", () => media);
});

const fixture = JSON.parse(
  readFileSync(new URL("../../fixtures/plans.json", import.meta.url), "utf8"),
) as PlansView;

const TOKENS: Tokens = { fresh: 52000, cached: 2200, output: 1500 };

describe("the requests card, narrow", () => {
  const html = renderToStaticMarkup(<RequestsCards view={fixture} stage="plan" />);

  it("is one card headed Requests a month with the plan's name", () => {
    expect(html.match(/<section /g)).toHaveLength(1);
    expect(html).toMatch(/<h2 id="requests-card-0"[^>]*>Requests a month<\/h2>/);
    expect(html).toContain("Opencode Go");
  });

  it("opens with the shared-limits sentence, then the read date", () => {
    expect(html).toContain(
      "Counts assume only that model is used. Limits are shared, so using one leaves less for the others.",
    );
    expect(html).toContain("Read 23 Dec 2026.");
  });

  it("lists five model blocks under the range and page lines, with no table", () => {
    expect(html).toContain("Models 1-5 of 11");
    expect(html).toContain("Page 1 of 3");
    expect(html).not.toContain("<table");
    expect(html.match(/<li /g)).toHaveLength(5);
    for (const label of ["Model", "Monthly limit", "Cost of this request", "Requests a month"]) {
      expect(html).toContain(`>${label}</dt>`);
    }
  });

  it("gives the select labelled Sort by and the direction button", () => {
    expect(html).toContain(">Sort by</label>");
    expect(html).toContain('aria-label="Sort direction, highest first"');
    expect([...html.matchAll(/<option value="([^"]*)"/g)].map((m) => m[1])).toEqual([
      "model",
      "monthly_limit",
      "cost",
      "requests",
    ]);
  });

  it("prints a peak model's second line with its own count", () => {
    expect(html).toContain("5,742 at peak, price ×2");
  });

  it("shows a null limit and no figure, and no pager when the models fit one page", () => {
    const plan = planOf("paid", {
      models: [{ ...pricedModel("paid/alpha", 0.1, 0.5, 0.01), monthly_limit_micros: null }],
    });
    const small = renderToStaticMarkup(<RequestsCard plan={plan} stage="plan" tokens={TOKENS} />);
    expect(small).toContain("No limit published");
    expect(small).toContain("No figure");
    expect(small).toContain("$0.00597");
    expect(small).not.toContain("Page 1 of");
    expect(small).not.toContain("Models 1-1");
  });
});

describe("the requests card, wide", () => {
  it("is a table of ten models under the range line, with a button per column and aria-sort", () => {
    wide = true;
    const html = renderToStaticMarkup(<RequestsCards view={fixture} stage="plan" />);
    expect(html).toContain("Models 1-10 of 11");
    expect(html).toContain("<table");
    expect(html).not.toContain(">Sort by</label>");
    expect(html.match(/<th scope="col"/g)).toHaveLength(4);
    expect(texts(html, "th", ' scope="col"')).toEqual([
      "Model",
      "Monthly limit",
      "Cost of this request",
      "Requests a month",
    ]);
    expect(html.match(/<th scope="col"[^>]*aria-sort="descending"/g)).toHaveLength(1);
    const head = html.slice(html.indexOf("<thead"), html.indexOf("</thead>"));
    expect(head.match(/<button type="button"/g)).toHaveLength(4);
    expect(html.match(/<tr /g)).toHaveLength(11);
    expect(html).toContain("No limit published");
    expect(html).toContain("No figure");
    expect(html.indexOf("deepseek-v4.1-flash")).toBeLessThan(html.indexOf("claude-haiku-5-5"));
  });

  it("puts aria-sort only on the sorted column, Requests a month at first", () => {
    wide = true;
    const html = renderToStaticMarkup(<RequestsCards view={fixture} stage="plan" />);
    const heads = [...html.matchAll(/<th scope="col"[^>]*>.*?<\/th>/g)].map((m) => ({
      text: m[0]
        .replace(/<[^>]*>/g, " ")
        .replace(/\s+/g, " ")
        .trim(),
      sort: /aria-sort="([^"]*)"/.exec(m[0])?.[1],
    }));
    expect(heads.find((head) => head.sort !== undefined)).toEqual({
      text: "Requests a month",
      sort: "descending",
    });
    expect(heads.filter((head) => head.sort !== undefined)).toHaveLength(1);
  });

  it("renders No figure at peak for a peak-priced model with a null limit", () => {
    const plan = planOf("paid", {
      models: [
        {
          ...pricedModel("paid/flash", 0.15, 0.6, 0.003),
          monthly_limit_micros: null,
          peak: {
            multiplier: 2,
            hours: [{ from: 1, to: 4 }],
            input_usd_per_mtok: 0.3,
            output_usd_per_mtok: 1.2,
            cache_read_usd_per_mtok: 0.006,
          },
        },
      ],
    });
    const html = renderToStaticMarkup(<RequestsCard plan={plan} stage="plan" tokens={TOKENS} />);
    expect(html).toContain("No figure at peak, price ×2");
  });

  it("labels each plan's pager nav distinctly", () => {
    const first = planOf("one", {
      models: Array.from({ length: 6 }, (_, at) => ({
        ...pricedModel(`one/m${at}`),
        monthly_limit_micros: 10_000_000,
      })),
    });
    const second = planOf("two", {
      models: Array.from({ length: 6 }, (_, at) => ({
        ...pricedModel(`two/m${at}`),
        monthly_limit_micros: 10_000_000,
      })),
    });
    const html = renderToStaticMarkup(
      <RequestsCards view={viewOf([first, second])} stage="plan" />,
    );
    const labels = [...html.matchAll(/<nav aria-label="([^"]*)"/g)].map((m) => m[1]);
    expect(labels).toEqual(["One models pages", "Two models pages"]);
  });
});

describe("when the requests card is left out", () => {
  it("is no card for a plan whose limits are all null or absent", () => {
    const view = viewOf([
      planOf("paid", { models: [pricedModel("paid/alpha")] }),
      planOf("free", { models: [{ ...pricedModel("free/beta"), monthly_limit_micros: null }] }),
    ]);
    expect(renderToStaticMarkup(<RequestsCards view={view} stage="plan" />)).toBe("");
  });

  it("is no card without a stage that has a recorded request", () => {
    expect(renderToStaticMarkup(<RequestsCards view={fixture} stage={null} />)).toBe("");
    expect(renderToStaticMarkup(<RequestsCards view={fixture} stage="missing" />)).toBe("");
  });
});
