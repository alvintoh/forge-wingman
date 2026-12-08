import { utcDay } from "./format";
import type { Point } from "./types";

/**
 * pointCardLines is what a merge point's card says, top to bottom: the PR, the day it merged and
 * the rate pooled over the trailing window the endpoint served.
 */
export function pointCardLines(point: Point, window: number): string[] {
  return [
    `PR #${point.pr}`,
    utcDay(point.merged_at),
    `Rewrite rate ${point.rate} over its last ${window} merged PRs`,
  ];
}

// clampedCardLeft keeps a card of width centred on centre inside the plot: its left edge no further
// left than x0 and no further right than the room x1 leaves it.
export function clampedCardLeft(centre: number, width: number, x0: number, x1: number): number {
  const left = centre - width / 2;
  return Math.min(Math.max(left, x0), Math.max(x0, x1 - width));
}

// adjacentPoint is the next point from a slot in step's direction that has a rate to card, or null
// at the end of the series. A slot with no rate and an open PR's slot are passed over.
export function adjacentPoint(from: number, step: -1 | 1, plottable: boolean[]): number | null {
  for (let i = from + step; i >= 0 && i < plottable.length; i += step) {
    if (plottable[i]) {
      return i;
    }
  }
  return null;
}

// PointCardState is a chart's open card and the point the keyboard is on. They differ after Escape:
// the card closes and the focus ring stays.
export type PointCardState = { active: number | null; focused: number | null };

export const POINT_CARD_CLOSED: PointCardState = { active: null, focused: null };

export type PointCardEvent =
  | { type: "hover"; index: number }
  | { type: "leave"; index: number }
  | { type: "focus"; index: number }
  | { type: "blur" }
  | { type: "press"; index: number }
  | { type: "close" };

/**
 * pointCardOn is the chart's card after an event: a hover or a press opens the card, a focus opens
 * it and marks the point, a blur clears both, Escape closes the card and keeps the focus ring, and
 * leaving a point whose focus it holds closes nothing.
 */
export function pointCardOn(state: PointCardState, event: PointCardEvent): PointCardState {
  switch (event.type) {
    case "hover":
      return { ...state, active: event.index };
    case "leave":
      return state.focused === event.index ? state : { ...state, active: null };
    case "focus":
      return { active: event.index, focused: event.index };
    case "blur":
      return POINT_CARD_CLOSED;
    case "press":
      return { ...state, active: event.index };
    case "close":
      return { ...state, active: null };
  }
}

// PointKeyAction is what a key on a focused point does: close its card, move focus to another point,
// or nothing.
export type PointKeyAction = { type: "close" } | { type: "focus"; index: number } | null;

/**
 * pointKeyAction reads a key on a point: Escape closes the card, the arrow keys move to the nearest
 * point in that direction, and any other key does nothing.
 */
export function pointKeyAction(from: number, key: string, plottable: boolean[]): PointKeyAction {
  if (key === "Escape") {
    return { type: "close" };
  }
  if (key !== "ArrowRight" && key !== "ArrowLeft") {
    return null;
  }
  const next = adjacentPoint(from, key === "ArrowRight" ? 1 : -1, plottable);
  return next === null ? null : { type: "focus", index: next };
}

// PointKeyEffects are what a handled key changes on the chart: the browser's own handling stops, the
// card closes, or focus moves to another point.
export type PointKeyEffects = {
  stop: () => void;
  close: () => void;
  focus: (index: number) => void;
};

/**
 * applyPointKey applies a key on a point: Escape stops the browser, closes the card and keeps the
 * focus ring, the arrow keys stop it and move focus, and any other key is left to the page.
 */
export function applyPointKey(
  from: number,
  key: string,
  plottable: boolean[],
  effects: PointKeyEffects,
): void {
  const action = pointKeyAction(from, key, plottable);
  if (action === null) {
    return;
  }
  effects.stop();
  if (action.type === "close") {
    effects.close();
  } else {
    effects.focus(action.index);
  }
}
