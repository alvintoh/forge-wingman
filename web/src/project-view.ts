import { ago } from "./ago";
import type { PhaseProgress, PhaseSnapshot, Project, WaitingTicket } from "./project-list";
import {
  alsoStartsWords,
  type BlockerStarts,
  idsOf,
  waitingFirst,
  waitingLine,
  waitingTickets,
} from "./project-waiting";

export const NOTHING_TO_START =
  "Cannot start as no ticket in this phase is ready to delegate. Please resolve them to start.";

export const REACH_REACHABLE = "reachable";
export const REACH_CHECKING = "checking";

// The refusals the dispatcher records for a start it did not carry out.
const refusalWords: Record<string, string> = {
  "phase-moved": "The last start was not carried out: the phase moved on.",
  "linear-unreadable": "The last start was not carried out: Linear could not be read.",
  "no-eligible-ticket": "The last start was not carried out: no ticket was ready to start.",
  "repository-unreachable":
    "The last start was not carried out: the repository could not be reached.",
  "no-current-phase": "The last start was not carried out: the project has no current phase.",
  "repository-unchecked":
    "The last start was not carried out: the repository had not been checked yet.",
};

export type StatePill = "CHECKING" | "STOPPING" | "STOPPED" | "RUNNING" | null;

// The project's state word, or null while it is idle.
export function projectState({ paused, queue, reach, snapshot }: Project): StatePill {
  if (reach.status === REACH_CHECKING) {
    return "CHECKING";
  }
  if (paused) {
    return queue.in_flight > 0 ? "STOPPING" : "STOPPED";
  }
  const queued = snapshot !== null && !snapshot.unreadable ? snapshot.queued : 0;
  return queue.in_flight > 0 || queued > 0 ? "RUNNING" : null;
}

// One status line of a card. The phone card keeps only the line marked `keep` (what is moving);
// the others show from md up and sit behind Details on a phone. `parts` is a line that may break at
// its semicolon, dropping it, where it does not fit on one line beside REMOVE. `moved` is the line of
// what is moving once the waiting line has taken its place: the Overview shows it only in Details.
export type StatusLine = {
  text: string;
  keep: boolean;
  parts?: readonly [string, string];
  moved?: boolean;
};

export type ProjectButton = "START" | "STOP" | "RESUME" | null;

// The view of one project: derived here from the list's fields alone.
export type ProjectView = {
  pill: StatePill;
  readable: PhaseSnapshot | null;
  phase: PhaseProgress | null;
  lines: StatusLine[];
  // The button the row shows, or null for none.
  button: ProjectButton;
  startable: boolean;
  notice: string | null;
  startDisabled: boolean;
  // The project's Auto-clear blockers and mark merged tickets Done setting,
  // which a server that does not hold it has on.
  clearBlockers: boolean;
  // The tickets waiting on a blocker, those that need me first.
  waiting: WaitingTicket[];
  // When a blocker nobody has started starts.
  starts: BlockerStarts;
  // Whether the row offers Details: only while a phase runs, drains or is held, or a ticket waits on
  // a blocker.
  hasDetails: boolean;
  // What START also starts from outside the phase, in words, or null.
  alsoStarts: string | null;
};

// What a screen asks of describe: `doneLine` words a project whose phases are all done as one line,
// "All N phases done; active …", which the Projects modal shows and the Overview card does not;
// `name` is the project's display name shown in the cannot-read note.
type DescribeOptions = { doneLine?: boolean; name?: string };

export function describe(
  project: Project,
  now: number,
  { doneLine = false, name = project.repository }: DescribeOptions = {},
): ProjectView {
  const { paused, queue, reach } = project;
  const snapshot = project.snapshot;
  const readable = snapshot !== null && !snapshot.unreadable ? snapshot : null;
  const queued = readable?.queued ?? 0;
  const working = queue.in_flight > 0 || queued > 0;

  const pill = projectState(project);

  const phases = readable?.phases ?? [];
  const index = phases.findIndex((p) => p.name === readable?.current);
  const phase = index >= 0 ? (phases[index] ?? null) : null;
  const activity = project.last_activity
    ? `Active ${ago(project.last_activity, now)}`
    : `Added ${ago(project.added_at, now)}`;

  const clearBlockers = project.clear_blockers !== false;
  const waiting = waitingFirst(waitingTickets(readable?.waiting), clearBlockers);
  const waits = waitingLine(waiting, clearBlockers);

  const lowerActivity = `${activity.charAt(0).toLowerCase()}${activity.slice(1)}`;
  const lines: StatusLine[] = [];
  const line = (text: string, keep = false) => lines.push({ text, keep });
  // The line of what is moving, which gives its place to the waiting line.
  const moving = (text: string) =>
    lines.push(waits === null ? { text, keep: true } : { text, keep: false, moved: true });
  if (readable !== null && phases.length === 0) {
    line(`No phases yet; ${lowerActivity}`, true);
  } else if (doneLine && readable !== null && readable.current === "" && !working && !paused) {
    // Every phase is done and nothing runs or is held.
    const progress = `All ${phases.length} ${phases.length === 1 ? "phase" : "phases"} done`;
    lines.push({
      text: `${progress}; ${lowerActivity}`,
      keep: true,
      parts: [progress, lowerActivity],
    });
  } else if (readable !== null) {
    const later = index >= 0 ? phases.length - 1 - index : 0;
    const locked =
      later === 0
        ? null
        : later === 1
          ? `Phase ${phases.length} locked`
          : `Phases ${index + 2}-${phases.length} locked`;
    if (pill === "STOPPING") {
      line("No new tickets start");
      moving(`${queue.in_flight} finishing, ${queue.held} queued held`);
    } else {
      if (phase !== null) {
        line(`${phase.done} of ${phase.total} tickets done`);
      }
      if (pill === "STOPPED" && queue.held > 0) {
        moving(`${queue.held} queued, held until resumed`);
      } else if (working) {
        moving(`${queue.in_flight} in flight, ${queued} queued`);
      } else if (locked !== null) {
        line(locked, true);
      }
    }
    line(activity);
  } else {
    line(activity, true);
  }
  if (waits !== null) {
    for (const other of lines) {
      other.keep = false;
    }
    // Before the activity, which ends every row.
    lines.splice(-1, 0, { text: waits, keep: true });
  }
  // A phone card always shows one status line: the last line when none is marked.
  if (!lines.some((l) => l.keep)) {
    lines.splice(-1, 1, { text: lines[lines.length - 1]?.text ?? activity, keep: true });
  }

  const quiet =
    readable !== null &&
    !paused &&
    queue.in_flight === 0 &&
    queue.held === 0 &&
    queued === 0 &&
    readable.in_flight.length === 0 &&
    !project.start_requested_at;
  const idle = quiet && (readable?.eligible.length ?? 0) > 0;
  const startable = idle && reach.status === REACH_REACHABLE;
  const nothingToStart =
    quiet && readable?.eligible.length === 0 && phase !== null && reach.status === REACH_REACHABLE;

  // Only a ticket the snapshot lists as queued or in flight brings its blockers by itself: a run the
  // queue alone counts is outside the phase.
  const handedOver = queued > 0 || (readable?.in_flight.length ?? 0) > 0;

  const button: ProjectButton =
    idle || nothingToStart
      ? "START"
      : pill === "RUNNING"
        ? "STOP"
        : pill === "STOPPING" || pill === "STOPPED"
          ? "RESUME"
          : null;

  let notice: string | null = null;
  if (project.start_requested_at) {
    notice = "Start requested, delegates on the next poll.";
  } else if (reach.status === REACH_CHECKING) {
    notice = "Checking on the next poll.";
  } else if (reach.status !== REACH_REACHABLE) {
    notice = unreachableWords(project, name, now);
  } else if (snapshot === null) {
    notice = "The phases have not been read yet.";
  } else if (project.start_refusal) {
    notice = refusalWords[project.start_refusal] ?? "The last start was not carried out.";
  } else if (nothingToStart) {
    notice = NOTHING_TO_START;
  }

  return {
    pill,
    readable,
    phase,
    lines,
    button,
    startable,
    notice,
    startDisabled: (idle && !startable) || nothingToStart,
    clearBlockers,
    waiting,
    starts:
      reach.status === REACH_REACHABLE ? blockerStarts(button, startable, pill, handedOver) : null,
    hasDetails: button === "STOP" || button === "RESUME" || waiting.length > 0,
    alsoStarts: clearBlockers ? alsoStartsWords(idsOf(readable?.also_starts)) : null,
  };
}

// blockerStarts follows the button shown, so a row never names one that is not there. A project that
// is finishing, whose START is disabled, or with nothing handed over while it runs or is stopped,
// promises nothing: once stopped it still needs START after RESUME.
function blockerStarts(
  button: ProjectButton,
  startable: boolean,
  pill: StatePill,
  handedOver: boolean,
): BlockerStarts {
  if (button === "STOP") {
    return handedOver ? "by itself" : null;
  }
  if (button === "RESUME" && pill === "STOPPED") {
    return handedOver ? "after RESUME" : null;
  }
  return button === "START" && startable ? "after START" : null;
}

// unreachableWords says why the dispatcher could not read the repository, from
// the closed set of reasons it records.
function unreachableWords(project: Project, name: string, now: number): string {
  const { repository, reach } = project;
  if (reach.reason === "not-found") {
    return `${repository} was not found, or Forge Wingman's GitHub App cannot see it. Check its name and access on GitHub to start a phase.`;
  }
  if (reach.reason === "forbidden" || reach.reason === "unauthorized") {
    const words = `Forge Wingman's GitHub App cannot read ${name}. Check it is installed on the repository, then refresh to check again.`;
    return reach.checked_at ? `${words} Last checked ${ago(reach.checked_at, now)}.` : words;
  }
  return `The dispatcher could not reach ${repository}. It is checked again on the next poll.`;
}
