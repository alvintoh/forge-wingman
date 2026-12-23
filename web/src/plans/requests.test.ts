import { describe, expect, it } from "bun:test";
import { readFileSync } from "node:fs";
import { peakOf, planOf, pricedModel } from "./sample";
import {
  INITIAL_SORT,
  changeCard,
  costText,
  directionLabel,
  directionWords,
  hasPublishedLimit,
  nextSort,
  publishesLimit,
  readOnText,
  requestCostPico,
  requestModels,
  requestsWithin,
  sortRequestModels,
} from "./requests";
import { isPlansView, UNCONFIRMED } from "./view";
import type { CardState, RequestModel } from "./requests";
import type { PricedModel, Tokens } from "./view";

const fixture: unknown = JSON.parse(
  readFileSync(new URL("../../fixtures/plans.json", import.meta.url), "utf8"),
);

const TOKENS: Tokens = { fresh: 52000, cached: 2200, output: 1500 };

const ABOVE = {
  context_tokens: 100000,
  input_usd_per_mtok: 0.5,
  output_usd_per_mtok: 2.5,
  cache_read_usd_per_mtok: 0.05,
};

describe("request cost and counts", () => {
  it("prices a request at off-peak rates and floors the count", () => {
    const model = pricedModel("paid/haiku", 0.1, 0.5, 0.01);
    expect(requestCostPico(model, TOKENS)).toBe(5_972_000_000);
    expect(requestsWithin(100_000_000, 5_972_000_000)).toBe(16744);
  });

  it("keeps the base rates at exactly the context threshold and leaves them one token past it", () => {
    const model: PricedModel = { ...pricedModel("paid/haiku", 0.1, 0.5, 0.01), above: ABOVE };
    expect(requestCostPico(model, { fresh: 99999, cached: 1, output: 1000 })).toBe(10_499_910_000);
    expect(requestCostPico(model, { fresh: 100000, cached: 1, output: 1000 })).toBe(52_500_050_000);
  });

  it("rounds once, on the total, for sub-picodollar rates and fractional multipliers", () => {
    const model: PricedModel = {
      ...pricedModel("paid/fine", 0.00000015, 0, 0),
      monthly_limit_micros: 10,
      peak: peakOf(1.5),
    };
    const [row] = requestModels(planOf("paid", { models: [model] }), {
      fresh: 20,
      cached: 0,
      output: 0,
    });
    expect(row).toMatchObject({
      costPico: 3,
      requests: 3_333_333,
      peak: { multiplier: 1.5, requests: 2_000_000 },
    });
  });

  it("applies the peak multiplier to the above tier's rates over the threshold", () => {
    const model: PricedModel = {
      ...pricedModel("paid/both", 0.1, 0.5, 0.01),
      above: ABOVE,
      monthly_limit_micros: 100_000_000,
      peak: peakOf(2),
    };
    const over = { fresh: 100000, cached: 1, output: 1000 };
    expect(requestCostPico(model, over, 2)).toBe(105_000_100_000);
    const [row] = requestModels(planOf("paid", { models: [model] }), over);
    expect(row).toMatchObject({
      costPico: 52_500_050_000,
      requests: 1904,
      peak: { multiplier: 2, requests: 952 },
    });
  });

  it("gives no figure for a null limit or a zero cost", () => {
    expect(requestsWithin(null, 5_972_000_000)).toBeNull();
    expect(requestsWithin(100_000_000, 0)).toBeNull();
  });

  it("gives only a peak-priced model a peak count", () => {
    const plan = planOf("paid", {
      models: [
        {
          ...pricedModel("paid/flash", 0.15, 0.6, 0.003),
          monthly_limit_micros: 100_000_000,
          peak: peakOf(2),
        },
        { ...pricedModel("paid/plain"), monthly_limit_micros: 100_000_000 },
        { ...pricedModel("paid/unlimited"), monthly_limit_micros: null, peak: peakOf(2) },
      ],
    });
    const rows = requestModels(plan, TOKENS);
    expect(rows[0]).toMatchObject({
      name: "flash",
      monthlyLimit: 100_000_000,
      costPico: 8_706_600_000,
      requests: 11485,
      peak: { multiplier: 2, requests: 5742 },
    });
    expect(rows[1]).toMatchObject({ name: "plain", requests: 16744, peak: null });
    expect(rows[2]).toMatchObject({
      monthlyLimit: null,
      requests: null,
      peak: { multiplier: 2, requests: null },
    });
  });

  it("gives a zero-cost model with a limit no figure, last by requests either way", () => {
    const plan = planOf("paid", {
      models: [
        { ...pricedModel("paid/a-free", 0, 0, 0), monthly_limit_micros: 100_000_000 },
        { ...pricedModel("paid/b-paid"), monthly_limit_micros: 100_000_000 },
      ],
    });
    const rows = requestModels(plan, TOKENS);
    expect(rows[0]).toMatchObject({ monthlyLimit: 100_000_000, costPico: 0, requests: null });
    for (const direction of ["asc", "desc"] as const) {
      const sorted = sortRequestModels(rows, { column: "requests", direction });
      expect(sorted.map((row) => row.name)).toEqual(["b-paid", "a-free"]);
    }
  });
});

function rowOf(
  name: string,
  monthlyLimit: number | null,
  costPico: number,
  requests: number | null,
): RequestModel {
  return { id: `paid/${name}`, name, monthlyLimit, costPico, requests, peak: null };
}

describe("sorting the requests card", () => {
  const rows = [rowOf("beta", 20, 2, 10), rowOf("alpha", 10, 3, 10), rowOf("gamma", null, 1, null)];

  it("starts on requests a month, most first", () => {
    expect(INITIAL_SORT).toEqual({ column: "requests", direction: "desc" });
    expect(sortRequestModels(rows, INITIAL_SORT).map((row) => row.name)).toEqual([
      "alpha",
      "beta",
      "gamma",
    ]);
  });

  it("gives each column its first direction, then reverses the same one", () => {
    expect(nextSort(INITIAL_SORT, "model")).toEqual({ column: "model", direction: "asc" });
    expect(nextSort(INITIAL_SORT, "monthly_limit")).toEqual({
      column: "monthly_limit",
      direction: "desc",
    });
    expect(nextSort(INITIAL_SORT, "cost")).toEqual({ column: "cost", direction: "asc" });
    expect(nextSort({ column: "cost", direction: "asc" }, "cost")).toEqual({
      column: "cost",
      direction: "desc",
    });
  });

  it("keeps a null limit last in either direction, with ties by name", () => {
    const descending = sortRequestModels(rows, { column: "monthly_limit", direction: "desc" });
    const ascending = sortRequestModels(rows, { column: "monthly_limit", direction: "asc" });
    expect(descending.map((row) => row.name)).toEqual(["beta", "alpha", "gamma"]);
    expect(ascending.map((row) => row.name)).toEqual(["alpha", "beta", "gamma"]);
    const byCost = sortRequestModels(rows, { column: "cost", direction: "asc" });
    expect(byCost.map((row) => row.name)).toEqual(["gamma", "beta", "alpha"]);
  });

  it("sorts by model both ways", () => {
    expect(
      sortRequestModels(rows, { column: "model", direction: "asc" }).map((r) => r.name),
    ).toEqual(["alpha", "beta", "gamma"]);
    expect(
      sortRequestModels(rows, { column: "model", direction: "desc" }).map((r) => r.name),
    ).toEqual(["gamma", "beta", "alpha"]);
  });

  it("orders two null limits by name in both directions", () => {
    const withTwoNulls = [rowOf("delta", null, 4, null), ...rows];
    expect(
      sortRequestModels(withTwoNulls, {
        column: "monthly_limit",
        direction: "desc",
      }).map((r) => r.name),
    ).toEqual(["beta", "alpha", "delta", "gamma"]);
    expect(
      sortRequestModels(withTwoNulls, {
        column: "monthly_limit",
        direction: "asc",
      }).map((r) => r.name),
    ).toEqual(["alpha", "beta", "delta", "gamma"]);
    expect(
      sortRequestModels(withTwoNulls, {
        column: "requests",
        direction: "desc",
      }).map((r) => r.name),
    ).toEqual(["alpha", "beta", "delta", "gamma"]);
  });

  it("orders all null-limit rows by name regardless of direction", () => {
    const allNull = ["gamma", "delta", "beta", "alpha"].map((name) => rowOf(name, null, 1, null));
    for (const column of ["monthly_limit", "requests"] as const) {
      for (const direction of ["asc", "desc"] as const) {
        expect(sortRequestModels(allNull, { column, direction }).map((row) => row.name)).toEqual([
          "alpha",
          "beta",
          "delta",
          "gamma",
        ]);
      }
    }
  });

  it("names the direction button by the column and direction", () => {
    expect(directionLabel(INITIAL_SORT)).toBe("Sort direction, highest first");
    expect(directionLabel({ column: "model", direction: "asc" })).toBe("Sort direction, A to Z");
    expect(directionLabel({ column: "model", direction: "desc" })).toBe("Sort direction, Z to A");
    expect(directionWords({ column: "cost", direction: "asc" })).toBe("lowest first");
  });
});

describe("a change to the card", () => {
  const now: CardState = { sort: INITIAL_SORT, page: 1, shape: "plan" };

  it("sorts by a column, or reverses the same one, from the first page", () => {
    const byCost = { column: "cost", direction: "asc" } as const;
    const sorted = changeCard(now, { kind: "column", column: "cost" });
    expect(sorted).toEqual({ sort: byCost, page: 0, shape: "plan" });
    expect(changeCard({ ...sorted, page: 1 }, { kind: "column", column: "cost" })).toEqual({
      sort: { column: "cost", direction: "desc" },
      page: 0,
      shape: "plan",
    });
  });

  it("flips the direction, keeping the column, from the first page", () => {
    const flipped = changeCard(now, { kind: "flip" });
    expect(flipped).toEqual({
      sort: { column: "requests", direction: "asc" },
      page: 0,
      shape: "plan",
    });
    expect(changeCard(flipped, { kind: "flip" }).sort).toEqual(INITIAL_SORT);
  });

  it("turns the page and keeps the sort", () => {
    expect(changeCard(now, { kind: "page", page: 2 })).toEqual({ ...now, page: 2 });
  });

  it("returns to the first page on a new shape and keeps the sort", () => {
    const byName: CardState = { ...now, sort: { column: "model", direction: "desc" } };
    expect(changeCard(byName, { kind: "shape", shape: "build" })).toEqual({
      sort: { column: "model", direction: "desc" },
      page: 0,
      shape: "build",
    });
  });
});

describe("the card's words and guard", () => {
  it("prints costs to five decimals", () => {
    expect(costText(5_972_000_000)).toBe("$0.00597");
    expect(costText(5_504_400_000)).toBe("$0.00550");
    expect(costText(0)).toBe("$0.00000");
  });

  it("words the read date and leaves it out when unconfirmed or absent", () => {
    expect(readOnText("2026-12-23")).toBe("Read 23 Dec 2026.");
    expect(readOnText("2026-01-05")).toBe("Read 5 Jan 2026.");
    expect(readOnText(UNCONFIRMED)).toBeNull();
    expect(readOnText(undefined)).toBeNull();
  });

  it("fails closed for malformed, out-of-range and non-string read dates", () => {
    expect(readOnText("2026-2-3")).toBeNull();
    expect(readOnText("2026-13-01")).toBeNull();
    expect(readOnText("2026-02-30")).toBeNull();
    expect(readOnText("2026-00-10")).toBeNull();
    expect(readOnText(20261223)).toBeNull();
    expect(readOnText({ toString: () => "2026-12-23" })).toBeNull();
    expect(readOnText("2024-02-29")).toBe("Read 29 Feb 2024.");
    expect(readOnText("2023-02-29")).toBeNull();
  });

  it("finds a plan with at least one published limit", () => {
    expect(hasPublishedLimit(planOf("a", { models: [pricedModel("a/m")] }))).toBe(false);
    const nullLimit = { ...pricedModel("a/m"), monthly_limit_micros: null };
    expect(hasPublishedLimit(planOf("a", { models: [nullLimit] }))).toBe(false);
    const zeroLimit = { ...pricedModel("a/m"), monthly_limit_micros: 0 };
    expect(publishesLimit(zeroLimit)).toBe(false);
    expect(hasPublishedLimit(planOf("a", { models: [zeroLimit] }))).toBe(false);
    const limited = { ...pricedModel("a/m"), monthly_limit_micros: 10_000_000 };
    expect(hasPublishedLimit(planOf("a", { models: [nullLimit, limited] }))).toBe(true);
  });

  it("accepts the new fields in the fixture and an answer missing either", () => {
    expect(isPlansView(fixture)).toBe(true);
    const body = JSON.parse(JSON.stringify(fixture));
    delete body.plans[0].limits_read_on;
    delete body.plans[0].models[0].monthly_limit_micros;
    expect(isPlansView(body)).toBe(true);
  });

  it("rejects a bad limit but tolerates an unreadable read date", () => {
    const body = JSON.parse(JSON.stringify(fixture));
    body.plans[0].models[0].monthly_limit_micros = -1;
    expect(isPlansView(body)).toBe(false);
    for (const bad of [12.5, "100"]) {
      const shape = JSON.parse(JSON.stringify(fixture));
      shape.plans[0].models[0].monthly_limit_micros = bad;
      expect(isPlansView(shape)).toBe(false);
    }
    const badDate = JSON.parse(JSON.stringify(fixture));
    badDate.plans[0].limits_read_on = 20261223;
    expect(isPlansView(badDate)).toBe(true);
    const impossibleDate = JSON.parse(JSON.stringify(fixture));
    impossibleDate.plans[0].limits_read_on = "2026-02-30";
    expect(isPlansView(impossibleDate)).toBe(true);
  });
});
