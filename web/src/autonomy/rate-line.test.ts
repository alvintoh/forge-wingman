import { describe, expect, it } from "bun:test";
import { projectRateLine, rateLine, widestProjectLine } from "./format";
import type { MergeState, Tile } from "./types";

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

  it("words a switch that is on for no project, never the raw token", () => {
    expect(rateLine(state({ effective: false, reason: "repository-off" }))).toBe(
      "Off: not switched on for any project; 12.2% rewrite rate over the last 30 merged PRs, within the 20% guideline",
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
  const tile: Tile = {
    prs: [1],
    asked: 30,
    agent_lines: 10,
    owner_lines: 1,
    rate: "11.8%",
    rate_value: 0.118,
    previous_rate_value: null,
    trend: "flat",
  };
  const on = { effective: true, reason: "on" };
  const off = (reason: string) => ({ effective: false, reason });
  const RATE = "11.8% rewrite rate over its last 30 merged PRs";

  it("words a project whose own choice is on, without the pooled guideline", () => {
    expect(projectRateLine(state({}), on, tile)).toBe(`On: ${RATE}`);
  });

  it("words a project whose own choice is off, whatever the others' are", () => {
    for (const merge of [state({}), state({ effective: false, reason: "repository-off" })]) {
      expect(projectRateLine(merge, off("repository-off"), tile)).toBe(
        `Off: not switched on for this project; ${RATE}`,
      );
    }
  });

  it("starts with what holds every project as the pooled line does", () => {
    const escaped = {
      effective: false,
      reason: "escaped",
      escaped_pr: 341,
      escaped_repo: "octo/other",
      escaped_by: 350,
    };
    for (const merge of [
      state({ effective: false, reason: "switch-off" }),
      state({ effective: false, reason: "switch-unread" }),
      state({ ...escaped, escaped_reason: "reverted" }),
      state({ ...escaped, escaped_reason: "fixed" }),
      state({ ...escaped, escaped_reason: "red-main" }),
    ]) {
      const lead = rateLine(merge).replace(/12\.2%.*$/, "");
      expect(lead).toMatch(/^Off: .+; $/);
      expect(projectRateLine(merge, off(merge.reason), tile)).toBe(`${lead}${RATE}`);
    }
  });

  it("says no rate, and never the pooled one, for a project with no measured PR", () => {
    const none = "no rewrite rate over its last 30 merged PRs";
    expect(projectRateLine(state({}), on, undefined)).toBe(`On: ${none}`);
    expect(projectRateLine(state({}), on, { ...tile, rate: "no rate", rate_value: null })).toBe(
      `On: ${none}`,
    );
    expect(projectRateLine(state({}), off("repository-off"), undefined)).toBe(
      `Off: not switched on for this project; ${none}`,
    );
  });

  it("leaves out a reason it does not know rather than showing its token", () => {
    expect(projectRateLine(state({}), off("held-by-a-new-rule"), tile)).toBe(`Off: ${RATE}`);
  });
});

describe("widestProjectLine", () => {
  it("is the off line of a project under the hold in force, at a three-digit rate", () => {
    const rate = "100.0% rewrite rate over its last 30 merged PRs";
    expect(widestProjectLine(state({}))).toBe(`Off: not switched on for this project; ${rate}`);
    expect(widestProjectLine(state({ effective: false, reason: "switch-off" }))).toBe(
      `Off: switched off by you; ${rate}`,
    );
  });
});
