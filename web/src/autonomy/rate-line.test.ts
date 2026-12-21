import { describe, expect, it } from "bun:test";
import { projectRateLine, rateLine, widestProjectLine } from "./format";
import type { MergeState } from "./types";

// state is the endpoint's auto-merge answer with the fields a test does not set
// left as the healthy default: the switch on, the rate under the guideline,
// nothing escaped.
function state(overrides: Partial<MergeState>): MergeState {
  return {
    switch_on: true,
    rate_value: "12.2%",
    guideline: "20.0%",
    window: 30,
    effective: true,
    reason: "on",
    rate_reason: "on",
    escaped_pr: 0,
    escaped_repo: "",
    escaped_by: 0,
    escaped_reason: "",
    escape_days: 7,
    ...overrides,
  };
}

describe("rateLine", () => {
  it("words a rate under the guideline as being within it, and says nothing of a hold", () => {
    const line = rateLine(state({}));
    expect(line).toBe(
      "On: 12.2% rewrite rate over the last 30 merged PRs, within the 20% guideline",
    );
    expect(line).not.toContain("hold");
    expect(line).not.toContain("bar");
  });

  it("calls a rate exactly at the guideline within it", () => {
    expect(rateLine(state({ rate_value: "20.0%" }))).toContain("within the 20% guideline");
  });

  it("shows a rate above the guideline and holds nothing", () => {
    const line = rateLine(
      state({ reason: "on", rate_reason: "above-guideline", rate_value: "25.0%" }),
    );
    expect(line).toBe(
      "On: 25.0% rewrite rate over the last 30 merged PRs, above the 20% guideline",
    );
    expect(line).not.toContain("off");
  });

  it("keeps the rate beside a switched-off line", () => {
    expect(rateLine(state({ switch_on: false, effective: false, reason: "switch-off" }))).toBe(
      "Off: switched off by you; 12.2% rewrite rate over the last 30 merged PRs, within the 20% guideline",
    );
  });

  it("keeps the rate beside an unreadable switch", () => {
    expect(rateLine(state({ switch_on: false, effective: false, reason: "switch-unread" }))).toBe(
      "Off: the auto-merge settings could not be read; 12.2% rewrite rate over the last 30 merged PRs, within the 20% guideline",
    );
  });

  it("says which rate could not be computed", () => {
    expect(rateLine(state({ rate_reason: "too-few-measured" }))).toContain(
      "the rate cannot be computed: fewer than 30 merged PRs are measured",
    );
    expect(rateLine(state({ rate_reason: "too-few-measured", window: 12 }))).toContain(
      "fewer than 12 merged PRs are measured",
    );
    expect(rateLine(state({ reason: "too-few-measured", rate_reason: "too-few-measured" }))).toBe(
      "Too few merged PRs are measured, or one carries an unmeasured commit.",
    );
    expect(rateLine(state({ rate_reason: "no-agent-lines" }))).toContain(
      "the measured PRs carry no agent lines",
    );
    expect(rateLine(state({ rate_reason: "evidence-unread" }))).toContain(
      "the measured merges could not be read",
    );
  });

  it("names the auto-merge that left main red and its revert", () => {
    const red = (escaped_by: number) =>
      rateLine(
        state({
          effective: false,
          reason: "escaped",
          escaped_pr: 7,
          escaped_repo: "octo/scratch",
          escaped_by,
          escaped_reason: "red-main",
        }),
      );
    expect(red(12)).toContain(
      "octo/scratch#7 left main failing its required checks; revert #12 waits for you; auto-merge is off until you switch it on again",
    );
    expect(red(0)).toContain(
      "octo/scratch#7 left main failing its required checks; auto-merge is off until you switch it on again",
    );
    expect(red(12)).not.toContain("days of merging");
  });

  it("names the escaped PR and how it escaped", () => {
    const reverted = rateLine(
      state({
        effective: false,
        reason: "escaped",
        escaped_pr: 341,
        escaped_repo: "octo/scratch",
        escaped_by: 350,
        escaped_reason: "reverted",
      }),
    );
    expect(reverted).toContain("octo/scratch#341 was reverted within 7 days of merging");
    expect(
      rateLine(
        state({
          reason: "escaped",
          escaped_pr: 341,
          escaped_repo: "octo/scratch",
          escaped_reason: "reverted",
          escape_days: 14,
        }),
      ),
    ).toContain("within 14 days of merging");
    expect(reverted).toContain("until you switch it on again");
    expect(reverted).toContain("within the 20% guideline");
    const fixed = rateLine(
      state({
        effective: false,
        reason: "escaped",
        escaped_pr: 344,
        escaped_repo: "octo/scratch",
        escaped_by: 350,
        escaped_reason: "fixed",
      }),
    );
    expect(fixed).toContain("octo/scratch#344 was named as fixed by #350");
  });
});

describe("projectRateLine", () => {
  const tile = {
    prs: [1],
    asked: 30,
    agent_lines: 10,
    owner_lines: 1,
    rate: "7.5%",
    rate_value: 0.075,
    previous_rate_value: null,
    trend: "flat" as const,
  };

  it("names the project, its trailing rate and the shared switch", () => {
    expect(projectRateLine("widgets", tile)).toBe(
      "widgets: 7.5% rewrite rate over its last 30 merged PRs. One switch for all projects.",
    );
  });

  it("says no rate while the window has none", () => {
    expect(projectRateLine("widgets", { ...tile, rate_value: null, rate: "no rate" })).toBe(
      "widgets: no rewrite rate over its last 30 merged PRs. One switch for all projects.",
    );
  });

  it("takes its window from the tile", () => {
    expect(projectRateLine("w", { ...tile, asked: 20 })).toContain("its last 20 merged PRs");
  });

  it("cuts a very long name so the line keeps its length", () => {
    const line = projectRateLine("x".repeat(80), tile);
    expect(line.startsWith(`${"x".repeat(23)}…: 7.5%`)).toBe(true);
    expect(line.length).toBe(projectRateLine("x".repeat(24), tile).length);
  });

  it("is never shorter than a capped project line, whatever window the tile asked for", () => {
    const widest = widestProjectLine(state({}), tile.asked).length;
    expect(widest).toBeGreaterThanOrEqual(projectRateLine("x".repeat(80), tile).length);
    expect(widestProjectLine(state({}), 100).length).toBeGreaterThan(widest);
  });
});
