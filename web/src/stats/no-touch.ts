import { isNumber, nullable, shape } from "../autonomy/guard";
import {
  describeTarget,
  isCountedWindow,
  baselineLine,
  type CountedWindow,
  type Noun,
  type TargetView,
} from "./target-rate";

export const NO_TOUCH_DEFINITION =
  "No-touch merges is the share of back-end PRs that merged with no commit or merge from you. Higher is better.";

type PRWindow = {
  passed: number;
  prs: number;
  // Null while the window holds fewer PRs than a rate is stated over.
  rate: number | null;
};

// The no-touch endpoint's answer, pooled across projects or one repository's (cmd/surface/no_touch.go).
export type NoTouch = {
  recent: PRWindow;
  baseline: PRWindow;
};

const hasWindowFields = shape<PRWindow>({
  passed: isNumber,
  prs: isNumber,
  rate: nullable(isNumber),
});

function counts({ passed, prs, rate }: PRWindow): CountedWindow {
  return { passed, count: prs, rate };
}

function isWindow(value: unknown): value is PRWindow {
  return hasWindowFields(value) && isCountedWindow(counts(value));
}

/** isNoTouch narrows the endpoint's answer to its two windows. */
export function isNoTouch(body: unknown): body is NoTouch {
  if (typeof body !== "object" || body === null) {
    return false;
  }
  if (!("recent" in body) || !isWindow(body.recent)) {
    return false;
  }
  return "baseline" in body && isWindow(body.baseline);
}

const BACK_END_PR: Noun = { one: "back-end PR", many: "back-end PRs" };
const MERGED = "merged";

/**
 * describeNoTouch words the endpoint's answer for the card, deciding on target from the raw counts;
 * name is the chosen project as the page names it, or null for every project.
 */
export function describeNoTouch(
  { recent, baseline }: NoTouch,
  name: string | null = null,
): TargetView {
  return describeTarget(
    counts(recent),
    { few: "Too few PRs", noun: BACK_END_PR, passed: MERGED, name },
    [baselineLine(counts(baseline), BACK_END_PR, MERGED)],
  );
}
