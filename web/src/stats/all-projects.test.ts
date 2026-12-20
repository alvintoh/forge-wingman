import { describe, expect, it } from "bun:test";
import { summaryRows } from "./all-projects";
import type { NoTouch } from "./no-touch";
import type { StatsAutonomy } from "./rewrite-line";
import type { RunSuccess } from "./run-success";
import type { Read } from "./use-read";

const success: RunSuccess = {
  recent: { passed: 22, runs: 30, rate: 22 / 30 },
  baseline: { passed: 88, runs: 100, rate: 0.88 },
};
const touch: NoTouch = {
  recent: { passed: 26, prs: 30, rate: 26 / 30 },
  baseline: { passed: 84, prs: 100, rate: 0.84 },
};
const rewrite = {
  auto_merge: { rate_value: "9.8%", guideline: "20%" },
} as unknown as StatsAutonomy;

function ready<T>(body: T, url: string): Read<T> {
  return { status: "ready", body, url };
}

describe("summaryRows", () => {
  it("words each pooled figure against what it is held to", () => {
    expect(summaryRows(ready(success, "/a"), ready(touch, "/b"), ready(rewrite, "/c"))).toEqual([
      { label: "Run success", figure: "73%", against: "target 90%" },
      { label: "No-touch merges", figure: "86%", against: "target 90%" },
      { label: "Rewrite rate", figure: "9.8%", against: "guideline 20%" },
    ]);
  });

  it("holds every row back while any read is out", () => {
    expect(
      summaryRows(ready(success, "/a"), { status: "loading" }, ready(rewrite, "/c")),
    ).toBeNull();
  });

  it("says a failed read in its row and keeps the others", () => {
    const rows = summaryRows(
      ready(success, "/a"),
      { status: "error", url: "/b" },
      ready(rewrite, "/c"),
    );
    expect(rows?.[1]).toEqual({ label: "No-touch merges", figure: "Not read", against: null });
    expect(rows?.[0].figure).toBe("73%");
  });

  it("says too few where no rate is stated yet", () => {
    const few: RunSuccess = {
      recent: { passed: 5, runs: 7, rate: null },
      baseline: { passed: 5, runs: 7, rate: null },
    };
    const unmeasured = {
      auto_merge: { rate_value: "n/a", guideline: "20%" },
    } as unknown as StatsAutonomy;
    const rows = summaryRows(ready(few, "/a"), ready(touch, "/b"), ready(unmeasured, "/c"));
    expect(rows?.[0]).toEqual({ label: "Run success", figure: "Too few", against: null });
    expect(rows?.[2].figure).toBe("Too few");
  });
});
