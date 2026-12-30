import { MONTHS } from "../sydney-date-time";

/** One account's pause on private-repository dispatch, as GET /api/github-minutes serves it. */
export type GitHubMinutesPause = {
  account: string;
  reason: string;
  paused_at: string;
  until: string;
};

export type GitHubMinutes = {
  pauses: GitHubMinutesPause[];
};

/** isGitHubMinutes narrows the minutes endpoint's answer. */
export function isGitHubMinutes(body: unknown): body is GitHubMinutes {
  if (typeof body !== "object" || body === null || !("pauses" in body)) {
    return false;
  }
  const pauses = body.pauses;
  return (
    Array.isArray(pauses) &&
    pauses.every((value: unknown) => {
      if (typeof value !== "object" || value === null) {
        return false;
      }
      if (!("account" in value) || typeof value.account !== "string") {
        return false;
      }
      if (!("reason" in value) || typeof value.reason !== "string") {
        return false;
      }
      if (
        !("paused_at" in value) ||
        typeof value.paused_at !== "string" ||
        Number.isNaN(Date.parse(value.paused_at))
      ) {
        return false;
      }
      if (
        !("until" in value) ||
        typeof value.until !== "string" ||
        Number.isNaN(Date.parse(value.until))
      ) {
        return false;
      }
      return true;
    })
  );
}

const UTC_DATE = new Intl.DateTimeFormat("en-US", {
  timeZone: "UTC",
  year: "numeric",
  month: "numeric",
  day: "numeric",
});

/** utcDate is an instant's UTC date, like "1 Jan 2027", or null for a text that is no instant. */
export function utcDate(instant: string): string | null {
  const time = Date.parse(instant);
  if (Number.isNaN(time)) {
    return null;
  }
  const parts = UTC_DATE.formatToParts(time);
  const day = parts.find((part) => part.type === "day")?.value ?? "";
  const monthNumber = Number(parts.find((part) => part.type === "month")?.value ?? "");
  const year = parts.find((part) => part.type === "year")?.value ?? "";
  return `${day} ${MONTHS[monthNumber - 1]} ${year}`;
}

/** pauseWords says what the pause is, why, and when it ends, in words the page shows. */
export function pauseWords(pause: GitHubMinutesPause): string {
  const until = utcDate(pause.until);
  const reason = pause.reason.trim().replace(/\.$/, "");
  const when = until === null ? pause.until : until;
  return `${reason} for ${pause.account}. Private builds are paused until ${when} (UTC). Public builds continue.`;
}
