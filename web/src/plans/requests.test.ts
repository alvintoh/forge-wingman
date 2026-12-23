import { describe, expect, it } from "bun:test";
import { readFileSync } from "node:fs";
import { planOf, pricedModel } from "./sample";
import {
  INITIAL_SORT,
  costText,
  directionLabel,
  directionWords,
  hasPublishedLimit,
  nextSort,
  peakLine,
  readOnText,
  requestCostPico,
  requestModels,
  requestsWithin,
  sortRequestModels,
} from "./requests";
import { isPlansView, UNCONFIRMED } from "./view";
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

// Mirrors the server's float math.Round in internal/providers/comparison.go requestsWithin.
function serverCostPico(model: PricedModel, tokens: Tokens, multiplier = 1): number {
  const context = tokens.fresh + tokens.cached;
  const rates = model.above !== null && context > model.above.context_tokens ? model.above : model;
  const input = rates.input_usd_per_mtok * multiplier;
  const output = rates.output_usd_per_mtok * multiplier;
  const cacheRead = rates.cache_read_usd_per_mtok * multiplier;
  const costUSD =
    (tokens.fresh * input + tokens.output * output + tokens.cached * cacheRead) / 1_000_000;
  return Math.round(costUSD * 1_000_000_000_000);
}

describe("request cost and counts", () => {
  it("matches the server's whole-picodollar counts at off-peak rates", () => {
    const model = pricedModel("paid/haiku", 0.1, 0.5, 0.01);
    expect(requestCostPico(model, TOKENS)).toBe(5_972_000_000);
    expect(requestsWithin(100_000_000, 5_972_000_000)).toBe(16744);
  });

  it("uses the above rates only when fresh plus cached passes the threshold", () => {
    const model: PricedModel = { ...pricedModel("paid/haiku", 0.1, 0.5, 0.01), above: ABOVE };
    expect(requestCostPico(model, TOKENS)).toBe(5_972_000_000);
    const over = { fresh: 100000, cached: 1, output: 1500 };
    const aboveRates = {
      ...model,
      above: null,
      input_usd_per_mtok: 0.5,
      output_usd_per_mtok: 2.5,
      cache_read_usd_per_mtok: 0.05,
    };
    expect(requestCostPico(model, over)).toBe(requestCostPico(aboveRates, over));
  });

  it("rounds once on the exact total for sub-picodollar rates and fractional multipliers", () => {
    const model: PricedModel = {
      ...pricedModel("paid/fine", 0.00000015, 0, 0),
      monthly_limit_micros: 10,
      peak: {
        multiplier: 1.5,
        hours: [{ from: 1, to: 4 }],
        input_usd_per_mtok: 0.000000225,
        output_usd_per_mtok: 0,
        cache_read_usd_per_mtok: 0,
      },
    };
    const tokens = { fresh: 20, cached: 0, output: 0 };
    expect(requestCostPico(model, tokens)).toBe(3);
    expect(requestCostPico(model, tokens, 1.5)).toBe(5);
    expect(requestCostPico(model, tokens)).toBe(serverCostPico(model, tokens));
    expect(requestCostPico(model, tokens, 1.5)).toBe(serverCostPico(model, tokens, 1.5));
    const [row] = requestModels(planOf("paid", { models: [model] }), tokens);
    expect(row?.requests).toBe(3_333_333);
    expect(row?.peakRequests).toBe(2_000_000);
  });

  it("applies the peak multiplier to the above tier's rates over the threshold", () => {
    const model: PricedModel = {
      ...pricedModel("paid/both", 0.1, 0.5, 0.01),
      above: ABOVE,
      monthly_limit_micros: 100_000_000,
      peak: {
        multiplier: 2,
        hours: [{ from: 1, to: 4 }],
        input_usd_per_mtok: 0.2,
        output_usd_per_mtok: 1,
        cache_read_usd_per_mtok: 0.02,
      },
    };
    const over = { fresh: 100000, cached: 1, output: 1000 };
    expect(requestCostPico(model, over)).toBe(52_500_050_000);
    expect(requestCostPico(model, over, 2)).toBe(105_000_100_000);
    expect(requestCostPico(model, over)).toBe(serverCostPico(model, over));
    expect(requestCostPico(model, over, 2)).toBe(serverCostPico(model, over, 2));
    const [row] = requestModels(planOf("paid", { models: [model] }), over);
    expect(row?.costPico).toBe(52_500_050_000);
    expect(row?.requests).toBe(1904);
    expect(row?.peakRequests).toBe(952);
  });

  it("applies the peak multiplier to the same tier's rates", () => {
    const model: PricedModel = {
      ...pricedModel("paid/flash", 0.15, 0.6, 0.003),
      peak: {
        multiplier: 2,
        hours: [{ from: 1, to: 4 }],
        input_usd_per_mtok: 0.3,
        output_usd_per_mtok: 1.2,
        cache_read_usd_per_mtok: 0.006,
      },
    };
    expect(requestCostPico(model, TOKENS, 2)).toBe(2 * requestCostPico(model, TOKENS));
  });

  it("gives no figure for a null limit or a zero cost", () => {
    expect(requestsWithin(null, 5_972_000_000)).toBeNull();
    expect(requestsWithin(100_000_000, 0)).toBeNull();
    expect(requestsWithin(0, 5_972_000_000)).toBe(0);
  });

  it("lists a plan's models with costs, counts and the peak line", () => {
    const plan = planOf("paid", {
      models: [
        {
          ...pricedModel("paid/flash", 0.15, 0.6, 0.003),
          monthly_limit_micros: 100_000_000,
          peak: {
            multiplier: 2,
            hours: [{ from: 1, to: 4 }],
            input_usd_per_mtok: 0.3,
            output_usd_per_mtok: 1.2,
            cache_read_usd_per_mtok: 0.006,
          },
        },
        { ...pricedModel("paid/plain"), monthly_limit_micros: null },
      ],
    });
    const rows = requestModels(plan, TOKENS);
    expect(rows[0]).toMatchObject({
      name: "flash",
      monthlyLimit: 100_000_000,
      costPico: 8_706_600_000,
      requests: 11485,
      peakMultiplier: 2,
      peakRequests: 5742,
    });
    expect(peakLine(rows[0]!)).toBe("5,742 at peak, price ×2");
    expect(rows[1]).toMatchObject({
      name: "plain",
      monthlyLimit: null,
      requests: null,
      peakRequests: null,
    });
  });
});

describe("sorting the requests card", () => {
  const rows = [
    {
      id: "paid/beta",
      name: "beta",
      monthlyLimit: 20,
      costPico: 2,
      requests: 10,
      peakMultiplier: null,
      peakRequests: null,
    },
    {
      id: "paid/alpha",
      name: "alpha",
      monthlyLimit: 10,
      costPico: 3,
      requests: 10,
      peakMultiplier: null,
      peakRequests: null,
    },
    {
      id: "paid/gamma",
      name: "gamma",
      monthlyLimit: null,
      costPico: 1,
      requests: null,
      peakMultiplier: null,
      peakRequests: null,
    },
  ];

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
    const deltaNull = {
      id: "paid/delta",
      name: "delta",
      monthlyLimit: null,
      costPico: 4,
      requests: null,
      peakMultiplier: null,
      peakRequests: null,
    };
    const withTwoNulls = [deltaNull, ...rows];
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
    const allNull = ["gamma", "delta", "beta", "alpha"].map((name) => ({
      id: `paid/${name}`,
      name,
      monthlyLimit: null,
      costPico: 1,
      requests: null,
      peakMultiplier: null,
      peakRequests: null,
    }));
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
    expect(hasPublishedLimit(planOf("a", { models: [zeroLimit] }))).toBe(true);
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
