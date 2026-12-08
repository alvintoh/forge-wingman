import { describe, expect, it } from "bun:test";
import {
  POINT_CARD_CLOSED,
  adjacentPoint,
  applyPointKey,
  clampedCardLeft,
  pointCardLines,
  pointCardOn,
  pointKeyAction,
} from "./point-card";

describe("pointCardLines", () => {
  it("names the PR, the day it merged and the rate over the served window", () => {
    expect(
      pointCardLines(
        {
          repo: "acme/widgets",
          pr: 482,
          merged_at: "2026-12-07T15:00:00Z",
          rate: "14.0%",
          rate_value: 0.14,
        },
        30,
      ),
    ).toEqual(["PR #482", "12-07", "Rewrite rate 14.0% over its last 30 merged PRs"]);
  });

  it("reads the window it is given, not a fixed one", () => {
    expect(
      pointCardLines(
        {
          repo: "acme/widgets",
          pr: 7,
          merged_at: "2026-12-07T15:00:00Z",
          rate: "9.8%",
          rate_value: 0.098,
        },
        12,
      ),
    ).toContain("Rewrite rate 9.8% over its last 12 merged PRs");
  });
});

describe("clampedCardLeft", () => {
  it("centres the card on its point while the plot has room", () => {
    expect(clampedCardLeft(200, 100, 34, 400)).toBe(150);
  });

  it("keeps the card inside the plot at either edge", () => {
    expect(clampedCardLeft(50, 100, 34, 400)).toBe(34);
    expect(clampedCardLeft(380, 100, 34, 400)).toBe(300);
  });

  it("pins a card wider than the plot to the plot's left edge", () => {
    expect(clampedCardLeft(100, 500, 34, 400)).toBe(34);
  });
});

describe("adjacentPoint", () => {
  // Slots 0, 2 and 3 carry a rate; 1 is a gap and 4 is an open PR with none.
  const plottable = [true, false, true, true, false];

  it("steps to the next point in the direction, passing gaps and open slots", () => {
    expect(adjacentPoint(0, 1, plottable)).toBe(2);
    expect(adjacentPoint(2, -1, plottable)).toBe(0);
  });

  it("returns nothing at the end of the series", () => {
    expect(adjacentPoint(3, 1, plottable)).toBeNull();
    expect(adjacentPoint(0, -1, plottable)).toBeNull();
  });
});

describe("pointCardOn", () => {
  it("opens the card on hover without taking the keyboard's point", () => {
    const state = pointCardOn(POINT_CARD_CLOSED, { type: "hover", index: 3 });
    expect(state).toEqual({ active: 3, focused: null });
  });

  it("opens the card and marks the point on focus", () => {
    expect(pointCardOn(POINT_CARD_CLOSED, { type: "focus", index: 2 })).toEqual({
      active: 2,
      focused: 2,
    });
  });

  it("closes the card and the ring on blur", () => {
    const focused = { active: 2, focused: 2 };
    expect(pointCardOn(focused, { type: "blur" })).toEqual(POINT_CARD_CLOSED);
  });

  it("opens the card on a press", () => {
    const state = pointCardOn({ active: null, focused: 2 }, { type: "press", index: 4 });
    expect(state).toEqual({ active: 4, focused: 2 });
  });

  it("closes the card on leaving a point it does not hold focus on", () => {
    const state = pointCardOn({ active: 4, focused: 2 }, { type: "leave", index: 4 });
    expect(state).toEqual({ active: null, focused: 2 });
  });

  it("keeps the card open while the point it left still holds the keyboard", () => {
    const state = { active: 2, focused: 2 };
    expect(pointCardOn(state, { type: "leave", index: 2 })).toBe(state);
  });

  it("closes the card on Escape and keeps the focus ring", () => {
    expect(pointCardOn({ active: 2, focused: 2 }, { type: "close" })).toEqual({
      active: null,
      focused: 2,
    });
  });
});

describe("pointKeyAction", () => {
  // Slots 0, 2 and 3 carry a rate; 1 is a gap and 4 is an open PR with none.
  const plottable = [true, false, true, true, false];

  it("closes the card on Escape", () => {
    expect(pointKeyAction(2, "Escape", plottable)).toEqual({ type: "close" });
  });

  it("moves to the next point on either arrow, passing a gap", () => {
    expect(pointKeyAction(0, "ArrowRight", plottable)).toEqual({ type: "focus", index: 2 });
    expect(pointKeyAction(2, "ArrowLeft", plottable)).toEqual({ type: "focus", index: 0 });
  });

  it("does nothing on an arrow pointing off the series", () => {
    expect(pointKeyAction(3, "ArrowRight", plottable)).toBeNull();
    expect(pointKeyAction(0, "ArrowLeft", plottable)).toBeNull();
  });

  it("does nothing on any other key", () => {
    expect(pointKeyAction(2, "ArrowDown", plottable)).toBeNull();
    expect(pointKeyAction(2, "Tab", plottable)).toBeNull();
  });
});
describe("applyPointKey", () => {
  // Slots 0, 2 and 3 carry a rate; 1 is a gap and 4 is an open PR with none.
  const plottable = [true, false, true, true, false];

  function effects() {
    const calls: string[] = [];
    return {
      calls,
      stop: () => calls.push("stop"),
      close: () => calls.push("close"),
      focus: (index: number) => calls.push(`focus ${index}`),
    };
  }

  it("stops the browser and closes the card on Escape", () => {
    const on = effects();
    applyPointKey(2, "Escape", plottable, on);
    expect(on.calls).toEqual(["stop", "close"]);
  });

  it("stops the browser and moves focus on an arrow", () => {
    const on = effects();
    applyPointKey(0, "ArrowRight", plottable, on);
    expect(on.calls).toEqual(["stop", "focus 2"]);
  });

  it("leaves another key to the page", () => {
    const on = effects();
    applyPointKey(2, "Tab", plottable, on);
    expect(on.calls).toEqual([]);
  });

  it("leaves an arrow off the series to the page", () => {
    const on = effects();
    applyPointKey(3, "ArrowRight", plottable, on);
    expect(on.calls).toEqual([]);
  });
});
