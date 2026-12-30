import { sydneyDateTime } from "../sydney-date-time";

/** One account's pause on private builds, as GET /api/github-minutes serves it. */
export type GitHubMinutesPause = {
  account: string;
  reason: string;
  until: string;
};

export type GitHubMinutes = {
  pauses: GitHubMinutesPause[];
};

function isPause(value: unknown): value is GitHubMinutesPause {
  return (
    typeof value === "object" &&
    value !== null &&
    "account" in value &&
    typeof value.account === "string" &&
    "reason" in value &&
    typeof value.reason === "string" &&
    "until" in value &&
    typeof value.until === "string" &&
    !Number.isNaN(Date.parse(value.until))
  );
}

/** isGitHubMinutes narrows the minutes endpoint's answer. */
export function isGitHubMinutes(body: unknown): body is GitHubMinutes {
  return (
    typeof body === "object" &&
    body !== null &&
    "pauses" in body &&
    Array.isArray(body.pauses) &&
    body.pauses.every(isPause)
  );
}

/** pauseWords says why private builds are paused and when, on Sydney's clock, they start again. */
export function pauseWords({ account, reason, until }: GitHubMinutesPause): string {
  return `${reason} for ${account}. Private builds are paused until ${sydneyDateTime(until)}. One is tried each day in case GitHub allows it sooner. Public builds continue.`;
}
