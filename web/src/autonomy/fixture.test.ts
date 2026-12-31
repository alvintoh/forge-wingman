import { describe, expect, it } from "bun:test";
import autonomy from "../../fixtures/autonomy.json";
import { isRewrite } from "./guard";

describe("the Autonomy fixture", () => {
  it("names each PR's run by a ticket key, as the endpoint serves it", () => {
    const runs = autonomy.rewrite.prs.map((pr) => pr.run);
    expect(runs).toHaveLength(64);
    for (const run of runs) {
      expect(run).toMatch(/^[A-Z]+-\d+$/);
    }
  });

  it("reads the merge status window the endpoint serves", () => {
    // TrailingPRs in internal/dispatcher/rewrite.go; keep the two equal.
    expect(autonomy.auto_merge.window).toBe(30);
  });

  it("matches the rewrite shape the endpoint serves, open PRs included", () => {
    expect(isRewrite(autonomy.rewrite)).toBe(true);
  });

  it("carries two open PRs, oldest opened first, with their lines so far", () => {
    const open = autonomy.rewrite.open;
    expect(open.map((pr) => pr.pr)).toEqual([178, 179]);
    expect([open[0]?.agent_lines, open[0]?.owner_lines]).toEqual([460, 83]);
    expect([open[1]?.agent_lines, open[1]?.owner_lines]).toEqual([610, 0]);
  });

  it("serves one trailing rate for the tile, the newest PR, the series' last point and auto-merge", () => {
    const tile = autonomy.rewrite.tiles[0];
    const window = autonomy.rewrite.prs.filter((pr) => tile?.prs.includes(pr.pr));
    expect(tile?.rate).toBe("12.2%");
    expect(autonomy.auto_merge.rate_value).toBe(tile?.rate);
    expect(autonomy.rewrite.prs[0]?.trailing_10).toBe(tile?.rate);
    expect(autonomy.rewrite.series.at(-1)?.rate).toBe(tile?.rate);
    expect(tile?.owner_lines).toBe(window.reduce((sum, pr) => sum + pr.owner_lines, 0));
    expect(tile?.agent_lines).toBe(window.reduce((sum, pr) => sum + pr.agent_lines, 0));
    expect(tile?.rate_value).toBeCloseTo((tile?.owner_lines ?? 0) / (tile?.agent_lines ?? 1), 3);
  });

  it("checks each open PR's fields, and refuses a rewrite with no open list", () => {
    const row = {
      repo: "octo/scratch",
      pr: 7,
      url: "https://github.com/octo/scratch/pull/7",
      title: "an open PR",
      opened_at: "2026-10-15T09:00:00Z",
      agent_lines: 100,
      owner_lines: 5,
      rate: "5.0%",
      rate_value: 0.05,
    };
    const withOpen = (open: unknown) => ({ ...autonomy.rewrite, open });
    expect(isRewrite(withOpen([row]))).toBe(true);
    expect(isRewrite(withOpen([{ ...row, rate: "unmeasured commit", rate_value: null }]))).toBe(
      true,
    );
    for (const key of Object.keys(row)) {
      const { [key]: _gone, ...without } = row as Record<string, unknown>;
      expect(isRewrite(withOpen([without]))).toBe(false);
    }
    expect(isRewrite(withOpen([{ ...row, pr: "7" }]))).toBe(false);
    expect(isRewrite(withOpen([{ ...row, rate_value: undefined }]))).toBe(false);
    expect(isRewrite(withOpen(null))).toBe(false);
    const { open: _open, ...withoutOpen } = autonomy.rewrite;
    expect(isRewrite(withoutOpen)).toBe(false);
  });

  it("accepts a rewrite without review_others and refuses one malformed", () => {
    const { review_others: _others, ...byModel } = autonomy.rewrite.by_model;
    const older = { ...autonomy.rewrite, by_model: byModel };
    expect(isRewrite(older)).toBe(true);
    for (const broken of [
      { areas: "none", fix_review: "x" },
      { areas: [{ name: "data" }], fix_review: "x" },
      { areas: [], fix_review: 7 },
    ]) {
      expect(
        isRewrite({ ...autonomy.rewrite, by_model: { ...byModel, review_others: broken } }),
      ).toBe(false);
    }
  });
});
