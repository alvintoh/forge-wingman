import { describe, expect, it } from "bun:test";
import autonomy from "../../fixtures/autonomy.json";
import { isAutonomy } from "../autonomy/guard";
import { isStatsAutonomy, rewriteLine, type StatsAutonomy } from "./rewrite-line";

if (!isAutonomy(autonomy)) {
  throw new Error("the Autonomy fixture no longer matches the endpoint's shape");
}
const pooled: StatsAutonomy = autonomy;
const scoped = (over: Partial<StatsAutonomy>): StatsAutonomy => ({
  ...pooled,
  repo_rate: { rate_value: "8.9%", window: 30, rate_reason: "on" },
  ...over,
});

describe("rewriteLine", () => {
  it("words every project's rate with the models under it", () => {
    expect(rewriteLine(pooled, null)).toEqual({
      line: "Rewrite rate over the trailing 30 merged PRs is 12.2%; guideline 20%",
      models: true,
    });
  });

  it("words a chosen project's own rate, not every project's", () => {
    expect(rewriteLine(scoped({}), "forge-wingman")).toEqual({
      line: "Rewrite rate over the trailing 30 merged PRs is 8.9%; guideline 20%",
      models: true,
    });
  });

  it("says a chosen project with no merged PR has none, with no models", () => {
    const rewrite = { ...autonomy.rewrite, prs: [] };
    expect(rewriteLine(scoped({ rewrite }), "parallax")).toEqual({
      line: "No merged PR for parallax yet.",
      models: false,
    });
  });

  it("words a project's rate it could not measure by its reason", () => {
    const repo_rate = { rate_value: "0.0%", window: 30, rate_reason: "too-few-measured" };
    expect(rewriteLine(scoped({ repo_rate }), "forge-wingman").line).toBe(
      "Too few merged PRs are measured, or one carries an unmeasured commit.",
    );
  });

  it("does not read a chosen project's answer that carries no rate of its own", () => {
    expect(rewriteLine(pooled, "forge-wingman")).toEqual({
      line: "The rewrite rate could not be read.",
      models: false,
    });
  });
});

describe("isStatsAutonomy", () => {
  it("accepts every project's answer, which carries no repo rate", () => {
    expect(isStatsAutonomy(pooled)).toBe(true);
  });

  it("accepts a scoped answer with the repo's rate", () => {
    expect(isStatsAutonomy(scoped({}))).toBe(true);
  });

  it("rejects a repo rate of another shape", () => {
    expect(isStatsAutonomy({ ...pooled, repo_rate: { rate_value: 0.089 } })).toBe(false);
  });
});
