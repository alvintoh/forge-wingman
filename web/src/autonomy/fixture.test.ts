import { describe, expect, it } from "bun:test";
import autonomy from "../../fixtures/autonomy.json";
import { isRewrite } from "./guard";

describe("the Autonomy fixture", () => {
  it("names each PR's run by a ticket key, as the endpoint serves it", () => {
    const runs = autonomy.rewrite.prs.map((pr) => pr.run);
    expect(runs).toHaveLength(12);
    for (const run of runs) {
      expect(run).toMatch(/^[A-Z]+-\d+$/);
    }
  });

  it("reads the merge status window the endpoint serves", () => {
    // TrailingPRs in internal/dispatcher/rewrite.go; keep the two equal.
    expect(autonomy.auto_merge.window).toBe(10);
  });

  it("matches the rewrite shape the endpoint serves, open PRs included", () => {
    expect(isRewrite(autonomy.rewrite)).toBe(true);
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
});
