import { describe, expect, it } from "bun:test";
import autonomy from "../../fixtures/autonomy.json";
import {
  CAP,
  TREND_TICKS,
  buildAxis,
  dateGroups,
  mergeSlots,
  openOnTrend,
  trendSlots,
} from "./axis";
import { isAutonomy } from "./guard";
import { STRIP_PRS } from "./pr-strip";
import type { OpenPR } from "./types";

describe("the strip's own axis", () => {
  it("spreads its PRs over the strip's whole plot, however many merges the trend spans", () => {
    if (!isAutonomy(autonomy)) {
      throw new Error("the Autonomy fixture no longer matches the endpoint's shape");
    }
    const { prs, series } = autonomy.rewrite;
    const options = { width: 1280, padx: 26, gutter: 168, blank: 0.5, labels: 64 };
    const strip = buildAxis(mergeSlots([], prs.slice(0, STRIP_PRS)), options);
    const shared = buildAxis(mergeSlots(series, prs), { ...options, blank: 0, labels: undefined });

    const first = strip.xOfIndex(0);
    const last = strip.xOfIndex(strip.slots.length - 1);
    expect(first - strip.x0).toBeCloseTo(strip.step / 2);
    expect(strip.x1 - last).toBeCloseTo(strip.step / 2);

    // On the trend's axis the newest ten PRs sit right of its middle, as before.
    const [oldest] = strip.slots;
    const onShared = oldest && shared.xOfPR(oldest.repo, oldest.pr);
    expect(onShared).toBeGreaterThan(first);
  });

  it("draws the trend and the strip on a 0 to 60% axis whose last tick is the cap", () => {
    expect(CAP).toBe(0.6);
    expect(TREND_TICKS).toEqual([0, 0.2, 0.4, 0.6]);
  });
});

describe("the trend's axis", () => {
  it("appends open PRs after the merged slots, skipping one already merged", () => {
    if (!isAutonomy(autonomy)) {
      throw new Error("the Autonomy fixture no longer matches the endpoint's shape");
    }
    const { series, prs } = autonomy.rewrite;
    const merged = mergeSlots(series, prs);
    const [first] = merged;
    const duplicate: OpenPR = {
      repo: first?.repo ?? "",
      pr: first?.pr ?? 0,
      url: "",
      title: "",
      opened_at: "2026-03-01T00:00:00Z",
      agent_lines: 1,
      owner_lines: 0,
      rate: "0.0%",
      rate_value: 0,
    };
    const open: OpenPR = { ...duplicate, pr: 999, opened_at: "2026-03-02T00:00:00Z" };
    const slots = trendSlots(series, prs, [duplicate, open]);

    expect(slots).toHaveLength(merged.length + 1);
    expect(slots.at(-1)).toMatchObject({ pr: 999, open: true });
    expect(openOnTrend(series, prs, [duplicate, open])).toEqual([open]);
    expect(dateGroups(slots)).toEqual(dateGroups(merged));
  });
});
