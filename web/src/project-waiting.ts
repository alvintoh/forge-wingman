import type { WaitingTicket } from "./project-list";

/** What a blocker is doing, or the step it waits for me to take, worded to follow its id. */
export type WaitingReason = { mine: boolean; words: string };

/** When a blocker nobody has started starts, or null where the project's state promises nothing. */
export type BlockerStarts = "by itself" | "after RESUME" | "after START" | null;

// The START message names this many blockers, then counts the rest.
const NAMED_BLOCKERS = 3;

const mine = (words: string): WaitingReason => ({ mine: true, words });
const others = (words: string): WaitingReason => ({ mine: false, words });

const isRow = (value: unknown): value is Record<string, unknown> =>
  typeof value === "object" && value !== null;
const text = (value: unknown): string => (typeof value === "string" ? value : "");

/**
 * waitingTickets reads the tickets waiting on a blocker as served: anything but a list is none, a row
 * naming no ticket or no blocker is dropped, and any other field it lacks is empty.
 */
export function waitingTickets(served: unknown): WaitingTicket[] {
  const rows: unknown[] = Array.isArray(served) ? served : [];
  return rows
    .filter(isRow)
    .map((row) => ({
      id: text(row.id),
      title: text(row.title),
      blocker_id: text(row.blocker_id),
      blocker_title: text(row.blocker_title),
      reason: text(row.reason),
      stage: text(row.stage),
      phase: text(row.phase),
      needs_me: row.needs_me === true,
    }))
    .filter((ticket) => ticket.id !== "" && ticket.blocker_id !== "");
}

/** idsOf reads a list of ticket ids as served, dropping what is not one. */
export function idsOf(served: unknown): string[] {
  const ids: unknown[] = Array.isArray(served) ? served : [];
  return ids.map(text).filter((id) => id !== "");
}

/**
 * reasonOf words why a ticket waits. The words decide whether it is mine, not the row's `needs_me`:
 * that was read at the last poll, and the switch may have been turned since, so the count, the order
 * and the row always agree. A reason this version does not know reads as still open, and is mine when
 * `needs_me` says so.
 */
export function reasonOf(
  ticket: WaitingTicket,
  clearBlockers: boolean,
  starts: BlockerStarts,
): WaitingReason {
  switch (ticket.reason) {
    case "running":
      // A stage is the word that completes the sentence; any other reads as building.
      return others(ticket.stage.endsWith("ing") ? `is ${ticket.stage}.` : "is building.");
    case "queued":
      return others(
        ticket.phase === ""
          ? "is queued to start. It is in no phase."
          : `is queued to start, from ${ticket.phase}.`,
      );
    case "merging":
      return others("is merging by itself.");
    case "in-progress":
      return others("is in progress.");
    case "not-started":
      return clearBlockers
        ? others(`has not started yet.${starts === null ? "" : ` It starts ${starts}.`}`)
        : mine(
            "delegate it to Forge Wingman in Linear, or turn on Clear blockers automatically in Configuration.",
          );
    case "merge":
      return mine("merge its pull request, in Actions on Overview.");
    case "draft":
      return mine("its pull request is a draft. Finish it, then merge it.");
    case "merged":
      return mine(
        clearBlockers
          ? "it is merged. Do the check its ticket still lists, then mark it Done in Linear."
          : "it is merged. Mark it Done in Linear.",
      );
    case "stopped":
      return mine("its run stopped. Retry it, in Actions on Overview.");
    case "decision":
      return mine("it is waiting for your answer, in Actions on Overview.");
    case "held":
      return mine("remove its hold label in Linear.");
    case "by-hand":
      // The step is the blocker's own title; a server that knows none sends nothing or the id again.
      return mine(
        ticket.blocker_title === "" || ticket.blocker_title === ticket.blocker_id
          ? "open it in Linear and do it by hand."
          : ticket.blocker_title,
      );
    case "other-project":
      return mine("it is in another project. Start it there.");
    default:
      return ticket.needs_me ? mine("it is still open.") : { mine: false, words: "is still open." };
  }
}

// When a blocker starts changes no row's owner, so the count and the order do not ask.
const needsMe = (ticket: WaitingTicket, clearBlockers: boolean): boolean =>
  reasonOf(ticket, clearBlockers, null).mine;

/** waitingFirst puts the tickets that need me first, each group in the order served. */
export function waitingFirst(
  waiting: readonly WaitingTicket[],
  clearBlockers: boolean,
): WaitingTicket[] {
  return [
    ...waiting.filter((ticket) => needsMe(ticket, clearBlockers)),
    ...waiting.filter((ticket) => !needsMe(ticket, clearBlockers)),
  ];
}

/** waitingLine counts the tickets that wait and those that need me, or is null when none waits. */
export function waitingLine(
  waiting: readonly WaitingTicket[],
  clearBlockers: boolean,
): string | null {
  const total = waiting.length;
  if (total === 0) {
    return null;
  }
  const wait = `${total} ${total === 1 ? "waits" : "wait"} on a blocker`;
  const needing = waiting.filter((ticket) => needsMe(ticket, clearBlockers)).length;
  return needing === 0 ? wait : `${wait}; ${needing} ${needing === 1 ? "needs" : "need"} you`;
}

/** alsoStartsWords names the blockers from outside the phase that START also starts, or is null. */
export function alsoStartsWords(ids: readonly string[]): string | null {
  const [first, ...rest] = ids.slice(0, NAMED_BLOCKERS);
  if (first === undefined) {
    return null;
  }
  const more = ids.length - NAMED_BLOCKERS;
  if (more > 0) {
    rest.push(`${more} more`);
  }
  const last = rest.pop();
  const names = last === undefined ? first : `${[first, ...rest].join(", ")} and ${last}`;
  return `Also starts ${ids.length} ${ids.length === 1 ? "blocker" : "blockers"} from outside this phase: ${names}.`;
}
