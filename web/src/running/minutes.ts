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

/** pauseWords says until when, on Sydney's clock, private builds are paused, and whose when named. */
export function pauseWords({ account, until }: GitHubMinutesPause, named: boolean): string {
  return `Private builds paused until ${sydneyDateTime(until)}${named ? ` for ${account}` : ""}`;
}

/** PAUSE_WHY is why, under the pause. */
export const PAUSE_WHY = "GitHub minutes used up or a payment failed";
