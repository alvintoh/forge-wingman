import { afterAll, afterEach, describe, expect, it, mock } from "bun:test";
import { readFileSync } from "node:fs";
import { renderToStaticMarkup } from "react-dom/server";
import { elementsOf, press } from "../element-tree";
import { Pager } from "../pager";
import * as media from "../use-media";
import { texts } from "./html-text";
import { NativeSelect } from "./native-select";
import { peakOf, planOf, pricedModel, viewOf } from "./sample";
import { RequestsCard, RequestsCards, RequestsCardView } from "./requests-card";
import { INITIAL_SORT } from "./requests";
import type { CardChange, CardState, Sort } from "./requests";
import type { Plan, PlansView, Tokens } from "./view";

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

const PLAN = fixture.plans[0] as Plan;
const TOKENS: Tokens = { fresh: 52000, cached: 2200, output: 1500 };

const UNLIMITED_PEAK = planOf("paid", {
  models: [{ ...pricedModel("paid/flash", 0.15, 0.6, 0.003), peak: peakOf(2) }],
});

describe("the requests card, narrow", () => {
  const html = renderToStaticMarkup(<RequestsCards view={fixture} stage="plan" />);

  it("is one card headed Requests a month with the plan's name", () => {
    expect(html.match(/<section /g)).toHaveLength(1);
    expect(html).toMatch(/<h2 id="requests-card-0"[^>]*>Requests a month<\/h2>/);
    expect(html).toContain("Opencode Go");
  });

  it("opens with the shared-limits sentence and the read date in one paragraph", () => {
    expect(html).toContain(
      ">Counts assume only that model is used. Limits are shared, so using one leaves less for the others. Read 23 Dec 2026.</p>",
    );
  });

  it("lists five model blocks under the range and page lines, with no table", () => {
    expect(html).toContain("Models 1-5 of 11");
    expect(html).toContain("Page 1 of 3");
    expect(html).not.toContain("<table");
    expect(html.match(/<li /g)).toHaveLength(5);
    expect(texts(html, "h3")).toHaveLength(5);
    expect(texts(html, "h3")[0]).toBe("deepseek-v4.1-flash");
    expect(new Set(texts(html, "dt"))).toEqual(
      new Set(["Monthly limit", "Cost of this request", "Requests a month", "at peak, price ×2"]),
    );
  });

  it("gives the select labelled Sort by and the direction button", () => {
    const [, id = ""] = /<label for="([^"]+)"[^>]*>Sort by<\/label>/.exec(html) ?? [];
    expect(html).toContain(`<select id="${id}"`);
    expect(html).toContain('aria-label="Sort direction, highest first"');
    expect([...html.matchAll(/<option value="([^"]*)"/g)].map((m) => m[1])).toEqual([
      "model",
      "monthly_limit",
      "cost",
      "requests",
    ]);
  });

  it("gives a peak model's count its own labelled line, and a model without a peak none", () => {
    const [first = "", second = ""] = html.split("<li ").slice(1);
    expect(texts(first, "dt").slice(2)).toEqual(["Requests a month", "at peak, price ×2"]);
    expect(texts(first, "dd").slice(2)).toEqual(["11,485", "5,742"]);
    expect(texts(second, "dt")).toHaveLength(3);
  });

  it("gives the peak line no figure where the model has no published limit", () => {
    const small = renderToStaticMarkup(
      <RequestsCard plan={UNLIMITED_PEAK} stage="plan" tokens={TOKENS} />,
    );
    expect(texts(small, "dt")).toContain("at peak, price ×2");
    expect(small.match(/No figure/g)).toHaveLength(2);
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
    expect(html.match(/<th scope="row"/g)).toHaveLength(10);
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

  it("draws an arrow in every header, one-way and in ink only on the sorted column", () => {
    wide = true;
    const html = renderToStaticMarkup(<RequestsCard plan={PLAN} stage="plan" tokens={TOKENS} />);
    const heads = [...html.matchAll(/<th scope="col".*?<\/th>/g)].map((m) => m[0]);
    const paths = heads.map((head) => /<path d="([^"]*)"/.exec(head)?.[1]);
    const both = "M1 3l3 -3l3 3M1 7l3 3l3 -3";
    expect(paths).toEqual([both, both, both, "M4 0v10M0 6l4 4l4 -4"]);
    expect(heads.map((head) => head.includes("font-semibold text-ink"))).toEqual([
      false,
      false,
      false,
      true,
    ]);
  });

  it("puts the peak words under the cost and the peak count under the count", () => {
    wide = true;
    const html = renderToStaticMarkup(<RequestsCard plan={PLAN} stage="plan" tokens={TOKENS} />);
    const [, first = "", second = ""] = html.split("<tr ").slice(1);
    const cells = (row: string) =>
      [...row.matchAll(/<td[^>]*>(.*?)<\/td>/g)].map((m) =>
        (m[1] ?? "").split("<span").map((part) => part.replace(/^[^>]*>|<.*$/g, "")),
      );
    expect(cells(first)).toEqual([
      ["$100"],
      ["$0.00871", "at peak, price ×2"],
      ["11,485", "5,742"],
    ]);
    expect(second).not.toContain("at peak");
  });

  it("gives the peak line no figure where the model has no published limit", () => {
    wide = true;
    const html = renderToStaticMarkup(
      <RequestsCard plan={UNLIMITED_PEAK} stage="plan" tokens={TOKENS} />,
    );
    expect(texts(html, "td")).toEqual([
      "No limit published",
      "$0.00871at peak, price ×2",
      "No figureNo figure",
    ]);
  });

  it("names each plan's card and pager nav distinctly", () => {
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
    const names = [...html.matchAll(/<section aria-labelledby="([^"]*)"/g)].map((m) =>
      (m[1] ?? "").split(" ").map((id) => texts(html, "\\w+", ` id="${id}"`)[0]),
    );
    expect(names).toEqual([
      ["Requests a month", "One"],
      ["Requests a month", "Two"],
    ]);
  });
});

describe("the requests card's controls", () => {
  function drawn(isWide: boolean, sort: Sort = INITIAL_SORT) {
    const changes: CardChange[] = [];
    const elements = elementsOf(
      <RequestsCardView
        plan={PLAN}
        tokens={TOKENS}
        at={0}
        sort={sort}
        page={0}
        pageSize={5}
        wide={isWide}
        onChange={(change) => changes.push(change)}
      />,
      [Pager],
    );
    const one = (type: unknown) => {
      const found = elements.filter((element) => element.type === type);
      expect(found).toHaveLength(1);
      return found[0]!;
    };
    return { changes, elements, one };
  }

  it("sorts by the column of each header pressed", () => {
    const { changes, elements } = drawn(true);
    for (const button of elements.filter((element) => element.type === "button")) {
      press(button, "onClick");
    }
    expect(changes).toEqual([
      { kind: "column", column: "model" },
      { kind: "column", column: "monthly_limit" },
      { kind: "column", column: "cost" },
      { kind: "column", column: "requests" },
    ]);
  });

  it("sorts by the column the select is set to, and ignores a value that is no column", () => {
    const { changes, one } = drawn(false);
    press(one("select"), "onChange", { target: { value: "cost" } });
    press(one("select"), "onChange", { target: { value: "other" } });
    expect(changes).toEqual([{ kind: "column", column: "cost" }]);
  });

  it("flips the direction by its button, which with the select states the sort", () => {
    const { changes, one } = drawn(false, { column: "model", direction: "asc" });
    expect(one("select").props.value).toBe("model");
    expect(one("button").props["aria-label"]).toBe("Sort direction, A to Z");
    press(one("button"), "onClick");
    expect(changes).toEqual([{ kind: "flip" }]);
  });

  it("sets the select in the sans face, leaving the shared select's default mono", () => {
    const select = (html: string) => /<select[^>]*class="([^"]*)"/.exec(html)?.[1];
    const card = renderToStaticMarkup(<RequestsCard plan={PLAN} stage="plan" tokens={TOKENS} />);
    const shared = renderToStaticMarkup(
      <NativeSelect id="shared" value="a" onChange={() => {}}>
        <option value="a">A</option>
      </NativeSelect>,
    );
    expect(select(card)).toContain("font-sans");
    expect(select(shared)).toContain("font-mono");
  });

  it("turns to the page the pager asks for", () => {
    const { changes, one } = drawn(false);
    press(one(Pager), "onPage", 2);
    expect(changes).toEqual([{ kind: "page", page: 2 }]);
  });
});

describe("the requests card's state", () => {
  const SHAPE = "plan:52000:2200:1500";
  const SECOND_PAGE: CardState = {
    sort: { column: "model", direction: "asc" },
    page: 1,
    shape: SHAPE,
  };

  function draw(stage: string, tokens: Tokens) {
    return renderToStaticMarkup(
      <RequestsCard plan={PLAN} stage={stage} tokens={tokens} initial={SECOND_PAGE} />,
    );
  }

  it("applies the changes its view reports", () => {
    let reported = false;
    function Reporting() {
      const card = RequestsCard({ plan: PLAN, stage: "plan", tokens: TOKENS });
      if (!reported) {
        reported = true;
        card.props.onChange({ kind: "page", page: 1 });
      }
      return card;
    }
    expect(renderToStaticMarkup(<Reporting />)).toContain("Models 6-10 of 11");
  });

  it("stays on its page while the request shape is the same", () => {
    expect(draw("plan", TOKENS)).toContain("Models 6-10 of 11");
  });

  it("returns to the first page and keeps the sort when the stage or a token count changes", () => {
    for (const html of [
      draw("build", TOKENS),
      draw("plan", { ...TOKENS, fresh: 52001 }),
      draw("plan", { ...TOKENS, cached: 2201 }),
      draw("plan", { ...TOKENS, output: 1501 }),
    ]) {
      expect(html).toContain("Models 1-5 of 11");
      expect(html).toContain('aria-label="Sort direction, A to Z"');
      expect(texts(html, "h3")[0]).toBe("claude-haiku-5-5");
    }
  });

  it("draws the same sort either side of 768px", () => {
    wide = true;
    expect(draw("plan", TOKENS)).toMatch(/<th scope="col" aria-sort="ascending"[^>]*>.*?Model</);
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
