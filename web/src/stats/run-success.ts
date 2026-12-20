import { isNumber, isString, nullable, shape } from "../autonomy/guard";
import {
  describeTarget,
  isCountedWindow,
  baselineLine,
  type CountedWindow,
  type Noun,
  type TargetView,
} from "./target-rate";

export const RUN_SUCCESS_DEFINITION =
  "Run success is the share of runs whose PR merged. Higher is better.";

type RunWindow = {
  passed: number;
  runs: number;
  // Null while the window holds fewer runs than a rate is stated over.
  rate: number | null;
};

type RunFailure = { class: string; count: number };

// The run success endpoint's answer: the failure is omitted when no run failed.
export type RunSuccess = {
  recent: RunWindow;
  baseline: RunWindow;
  failure?: RunFailure;
};

const hasWindowFields = shape<RunWindow>({
  passed: isNumber,
  runs: isNumber,
  rate: nullable(isNumber),
});

function isWindow(value: unknown): value is RunWindow {
  return hasWindowFields(value) && isCountedWindow(counts(value));
}

function counts({ passed, runs, rate }: RunWindow): CountedWindow {
  return { passed, count: runs, rate };
}

const isFailure = shape<RunFailure>({ class: isString, count: isNumber });

/** isRunSuccess narrows the endpoint's answer to both windows and, where it is there, the failure. */
export function isRunSuccess(body: unknown): body is RunSuccess {
  if (typeof body !== "object" || body === null) {
    return false;
  }
  if (!("recent" in body) || !isWindow(body.recent)) {
    return false;
  }
  if (!("baseline" in body) || !isWindow(body.baseline)) {
    return false;
  }
  return !("failure" in body) || isFailure(body.failure);
}

const RUN: Noun = { one: "run", many: "runs" };
const PASSED = "passed";

function failureLine(failure: RunFailure, failed: number): string {
  return `Top stop: ${failure.class.replaceAll("-", " ")}, ${failure.count} of ${failed} ${failed === 1 ? "failure" : "failures"}`;
}

/**
 * describeRunSuccess words the endpoint's answer for the card, deciding on target from the raw rate;
 * name is the chosen project as the page names it, or null for every project.
 */
export function describeRunSuccess(
  { recent, baseline, failure }: RunSuccess,
  name: string | null = null,
): TargetView {
  const details = [baselineLine(counts(baseline), RUN, PASSED)];
  if (failure !== undefined) {
    details.push(failureLine(failure, recent.runs - recent.passed));
  }
  return describeTarget(
    counts(recent),
    { few: "Too few runs", noun: RUN, passed: PASSED, name },
    details,
  );
}
