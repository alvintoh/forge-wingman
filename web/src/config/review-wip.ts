import { isNumber, shape } from "../autonomy/guard";

/** ReviewWIPView is the review-wip endpoint's answer: open PRs before new runs wait. */
export type ReviewWIPView = {
  review_wip: number;
};

/** isReviewWIPView narrows the review-wip endpoint's answer. */
export const isReviewWIPView = shape<ReviewWIPView>({ review_wip: isNumber });

/**
 * Review WIP's bounds, as the dispatcher holds them: at least one open pull request, and never
 * past the GitHub job limit (internal/dispatcher/admit.go).
 */
export const MIN_REVIEW_WIP = 1;
export const MAX_REVIEW_WIP = 20;

/** isWhole says whether text is one or more digits and nothing else. */
function isWhole(text: string): boolean {
  return /^\d+$/.test(text);
}

/** parsedReviewWip is text as the number it names, null when it is not a whole number. */
export function parsedReviewWip(text: string): number | null {
  return isWhole(text) ? Number(text) : null;
}

/** inReviewWipRange says whether text is a whole number the review-wip endpoint accepts. */
export function inReviewWipRange(text: string): boolean {
  const n = parsedReviewWip(text);
  return n !== null && n >= MIN_REVIEW_WIP && n <= MAX_REVIEW_WIP;
}

/** RANGE_WORDS is the correction for a whole number outside the bounds. */
const RANGE_WORDS = `Between ${MIN_REVIEW_WIP} and ${MAX_REVIEW_WIP}.`;

/** WHOLE_WORDS is the correction for text that is not a whole number. */
const WHOLE_WORDS = "Enter a whole number.";

/**
 * correctionWords is the message under the field for text that cannot be saved, or null when it
 * can. An empty field is left uncorrected so the owner can clear it and type a new value.
 */
export function correctionWords(text: string): string | null {
  if (text === "") {
    return null;
  }
  if (!isWhole(text)) {
    return WHOLE_WORDS;
  }
  return inReviewWipRange(text) ? null : RANGE_WORDS;
}

/** belowRunsWords says n is below m, the runs-per-repo cap runs are admitted under. */
export function belowRunsWords(n: number, m: number): string {
  return `Review WIP ${n} is below Runs per repo ${m}: runs will wait behind reviews.`;
}
