import { ago } from "../ago";

/** One run in flight, as GET /api/running serves it. */
export type RunningRun = {
  // The run and the attempt of it, which a removal names.
  run: string;
  attempt: number;
  ticket: string;
  repo: string;
  stage: string;
  // When the dispatcher claimed the run, RFC 3339 in UTC.
  claimed_at: string;
  // The ticket's title, empty when the run's row records none.
  title: string;
  // The minutes the run's stage may take.
  limit_minutes: number;
  // The run's newest progress report, read through progressWords: absent or null where it wrote
  // none, and whatever the endpoint sent where the report was malformed.
  progress?: unknown;
  // The Linear issue and the stage's Actions run, read through ticketLink and stageRunLink: empty
  // where the endpoint has none, and whatever it sent where the address is malformed.
  ticket_url?: unknown;
  stage_run_url?: unknown;
  // Whether the run already recorded how it ended; anything but true reads as still running.
  ended?: unknown;
  // How the owner's request to remove the run stands, read through removalStanding.
  removal?: unknown;
};

/** One run that left the list after the owner asked to remove it. */
export type RemovedRun = {
  ticket: string;
  repo: string;
  // Whether it ended by itself first, so its own result stands.
  ended_first: boolean;
};

/** What a row says of its removal: under way, or not made. */
export type RemovalStanding = "removing" | "failed";

// The percentage a bar turns defer at: the stage is close to the run limit.
export const DEFER_FROM_PERCENT = 80;

// The age past which a run's newest progress reads as stalled rather than recent, in seconds: two
// missed writes of the runner's report (progressInterval, internal/runner/progress_report.go), so
// the two change together.
const STALE_AFTER_SECONDS = 6 * 60;

// The whole minutes past which a handed-off run (its build finished, its checks running) reads as
// stuck: the timeouts of every job after the build, as internal/dispatcher/sweep.go adds them. Check
// 45, gate repair 35, second check 45, PR details 10, clash repair 35, pull request 10, record 10.
// Queue time between jobs is not counted, so a run that waits long for a machine can read as stuck.
const HANDOFF_STALE_AFTER_MINUTES = 190;

// The part of a run's newest progress report the row draws: its step count, the diff's added and
// removed lines, and how long ago the report was written. Its phase says whether the build is
// still writing or has finished and handed off to the checks; only "handoff" changes the caption.
type RunningProgress = {
  phase?: string;
  steps: number;
  lines: number;
  age_seconds: number;
};

function isRunningRun(row: unknown): row is RunningRun {
  if (typeof row !== "object" || row === null) {
    return false;
  }
  const {
    run,
    attempt,
    ticket,
    repo,
    stage,
    claimed_at: claimedAt,
    title,
    limit_minutes: limit,
  } = row as Record<string, unknown>;
  return (
    typeof run === "string" &&
    typeof attempt === "number" &&
    typeof ticket === "string" &&
    typeof repo === "string" &&
    typeof stage === "string" &&
    typeof claimedAt === "string" &&
    Number.isFinite(Date.parse(claimedAt)) &&
    typeof title === "string" &&
    typeof limit === "number" &&
    Number.isInteger(limit) &&
    limit > 0
  );
}

function isRemovedRun(row: unknown): row is RemovedRun {
  if (typeof row !== "object" || row === null) {
    return false;
  }
  const { ticket, repo, ended_first: endedFirst } = row as Record<string, unknown>;
  return typeof ticket === "string" && typeof repo === "string" && typeof endedFirst === "boolean";
}

/** removedRuns is the runs the endpoint's answer says lately left the list, dropping any it malformed. */
export function removedRuns(body: object): RemovedRun[] {
  return "removed" in body && Array.isArray(body.removed) ? body.removed.filter(isRemovedRun) : [];
}

/** removedWords says that a run left the list, and how. */
export function removedWords({ ticket, ended_first: endedFirst }: RemovedRun): string {
  return endedFirst
    ? `${ticket} finished before it could be removed. Its ticket is on hold.`
    : `${ticket} was removed. Its ticket is on hold.`;
}

/**
 * isRunning is the guard for the running endpoint's answer: every entry carries every field, so a
 * row the page cannot draw never reaches it.
 */
export function isRunning(body: unknown): body is { runs: RunningRun[] } {
  if (typeof body !== "object" || body === null || !("runs" in body)) {
    return false;
  }
  return Array.isArray(body.runs) && body.runs.every(isRunningRun);
}

// linkOn is the address when it is a string on the site the link names, and null otherwise, so a
// row with a missing or foreign address draws that link as absent rather than failing the read.
function linkOn(address: unknown, site: string): string | null {
  return typeof address === "string" && address.startsWith(site) ? address : null;
}

/** ticketLink is the run's Linear issue address, or null where the row has no usable one. */
export function ticketLink(run: RunningRun): string | null {
  return linkOn(run.ticket_url, "https://linear.app/");
}

/** stageRunLink is the address of the stage's GitHub Actions run, or null where the row has no usable one. */
export function stageRunLink(run: RunningRun): string | null {
  return linkOn(run.stage_run_url, "https://github.com/");
}

/** minutesOf is the whole minutes from the entry's claim to now, never negative. */
export function minutesOf(claimedAt: string, now: number): number {
  return Math.max(0, Math.floor((now - Date.parse(claimedAt)) / 60_000));
}

/** percentOf is those minutes against the run's limit, rounded down and held at 100. */
export function percentOf(minutes: number, limit: number): number {
  return Math.min(100, Math.floor((minutes * 100) / limit));
}

/** overdueBy is the whole minutes past the limit, zero up to and at it. */
export function overdueBy(minutes: number, limit: number): number {
  return Math.max(0, minutes - limit);
}

/** figureWords is the bar's figure: the percent of the limit, or the minutes past it. */
export function figureWords(minutes: number, limit: number): string {
  const over = overdueBy(minutes, limit);
  return over > 0 ? `overdue +${over}m` : `${percentOf(minutes, limit)}%`;
}

/** timeWords is a run's elapsed minutes against its limit: "41m of 60m". */
export function timeWords(minutes: number, limit: number): string {
  return `${minutes}m of ${limit}m`;
}

// isProgress is the guard for one report: every count a whole number from 0, as the endpoint
// bounds them. A report that fails it is one the row draws as absent.
function isProgress(value: unknown): value is RunningProgress {
  if (typeof value !== "object" || value === null) {
    return false;
  }
  const report = value as Record<string, unknown>;
  if ("phase" in report && typeof report.phase !== "string") {
    return false;
  }
  return [report.steps, report.lines, report.age_seconds].every(
    (count) => typeof count === "number" && Number.isInteger(count) && count >= 0,
  );
}

/**
 * A run's caption: the counts its newest report carries, then how long ago it was written; or, for
 * a run whose build finished, "Build finished" and how long its checks have been running.
 */
export type ProgressWords = {
  // "Step 14 · 128 lines", "Build finished", or "No progress yet".
  lead: string;
  // "2m ago", or "no update for 21m" once the report is stale; for a finished build "checks
  // running", "checks running for 4m" or "checks still running after 41m"; empty with no progress.
  age: string;
  // Whether the age is stale, and so reads in the defer colour.
  stale: boolean;
  // The whole caption, lead and age, for the tooltip a cut caption carries.
  full: string;
};

/**
 * progressWords is the caption under a run's bar: its step count and diff lines, then the age of
 * its newest report in the app's ago form, or "No progress yet" for a run that has written none.
 * A report the endpoint sent malformed draws as none rather than failing the read.
 */
export function progressWords(progress: unknown, now: number): ProgressWords {
  if (!isProgress(progress)) {
    return { lead: "No progress yet", age: "", stale: false, full: "No progress yet" };
  }
  const at = now - progress.age_seconds * 1000;
  if (progress.phase === "handoff") {
    const minutes = Math.floor(progress.age_seconds / 60);
    const handoffStale = minutes > HANDOFF_STALE_AFTER_MINUTES;
    const lead = "Build finished";
    const age = handoffStale
      ? `checks still running after ${ago(at, now, "")}`
      : minutes < 1
        ? "checks running"
        : `checks running for ${ago(at, now, "")}`;
    return { lead, age, stale: handoffStale, full: `${lead} · ${age}` };
  }
  const stale = progress.age_seconds > STALE_AFTER_SECONDS;
  const lead = `Step ${progress.steps} · ${plural(progress.lines, "line")}`;
  const age = stale ? `no update for ${ago(at, now, "")}` : ago(at, now);
  return { lead, age, stale, full: `${lead} · ${age}` };
}

/** The longest figure and time, in characters, across the runs of one card. */
export type ColumnChars = { figure: number; time: number };

/** columnChars sizes the card's figure and time columns from every run in scope. */
export function columnChars(runs: readonly RunningRun[], now: number): ColumnChars {
  let figure = 0;
  let time = 0;
  for (const { claimed_at: claimedAt, limit_minutes: limit } of runs) {
    const minutes = minutesOf(claimedAt, now);
    figure = Math.max(figure, figureWords(minutes, limit).length);
    time = Math.max(time, timeWords(minutes, limit).length);
  }
  return { figure, time };
}

/** The projects' queued and held counts, narrowed to one project or summed over several. */
export type QueueCounts = { queued: number; held: number };

/** barWords is a bar's accessible name: the minutes used and the share of the limit or the minutes past it. */
export function barWords(ticket: string, minutes: number, limit: number): string {
  const over = overdueBy(minutes, limit);
  const standing =
    over > 0
      ? `${plural(over, "minute")} over the ${limit} minute limit`
      : `${percentOf(minutes, limit)} percent of the ${limit} minute limit`;
  return `${ticket}: ${plural(minutes, "minute")} used, ${standing}`;
}

function plural(count: number, noun: string): string {
  return `${count} ${noun}${count === 1 ? "" : "s"}`;
}

/**
 * queueWords is the muted line under the runs: what the projects have queued, then what a stopped
 * or stopping one holds back until it is resumed. A project holding its queue back says nothing
 * about a queue it does not have.
 */
export function queueWords({ queued, held }: QueueCounts): string {
  if (held === 0) {
    return `${queued} queued`;
  }
  return queued === 0
    ? `${held} held until resumed`
    : `${queued} queued, ${held} held until resumed`;
}
