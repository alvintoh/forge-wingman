import { postJSON } from "./post-json";
import type { Project } from "./project-list";

const LEAVES = "It leaves this list and the dispatcher stops taking its tickets.";
const UNTOUCHED =
  "Nothing changes in Linear or on GitHub: its tickets, repository and pull requests stay as they are.";
const AGAIN = "You can add it again later.";
export const NOT_REMOVED = "The removal was not made. Nothing changed; try again.";

/** removedWords is the status line a removal leaves on the Projects page. */
export function removedWords(name: string): string {
  return `${name} was removed.`;
}

function queuedTickets(n: number): string {
  return n === 1 ? "1 queued ticket" : `${n} queued tickets`;
}

/**
 * removalWords is the confirm's paragraph for project: what removal does, what happens to the work
 * in flight and queued, with the project's own counts, and what it leaves alone. A stopped project's
 * queued tickets are the ones held; adding it back starts it unpaused, which the paragraph says.
 */
export function removalWords({ paused, queue, snapshot }: Project): string {
  const flight = queue.in_flight;
  const queued = paused
    ? queue.held
    : snapshot !== null && !snapshot.unreadable
      ? snapshot.queued
      : 0;
  const runs =
    flight === 1 ? "The 1 run in flight finishes" : `The ${flight} runs in flight finish`;
  const wait = `its ${queuedTickets(queued)} ${queued === 1 ? "waits" : "wait"} until you add it again, and then ${queued === 1 ? "runs" : "run"}${paused ? ": adding it back does not keep it stopped" : ""}.`;
  if (flight > 0 && queued > 0) {
    return `${LEAVES} ${runs}; ${wait} ${UNTOUCHED}`;
  }
  if (flight > 0) {
    return `${LEAVES} ${runs}. ${UNTOUCHED}`;
  }
  if (queued > 0) {
    return `${LEAVES} ${wait.charAt(0).toUpperCase()}${wait.slice(1)} ${UNTOUCHED}`;
  }
  return `${LEAVES} ${UNTOUCHED} ${AGAIN}`;
}

/** Where a removal is: not sent, under way, or refused. */
export type RemovalStatus = "idle" | "removing" | "failed";

// requestRemoval asks the surface to remove repository from the list. A 404 is a project already
// gone from it (the CLI removed it while the confirm was open), which is the outcome asked for.
async function requestRemoval(repository: string): Promise<boolean> {
  try {
    const response = await postJSON("/api/projects/remove", { repository });
    if (response.ok || response.status === 404) {
      return true;
    }
    throw new Error(`the remove endpoint answered ${response.status}`);
  } catch (err: unknown) {
    console.error("projectRemoveNotMade", err);
    return false;
  }
}

type RemovalSteps = {
  setStatus: (status: RemovalStatus) => void;
  // Whether the confirm this removal was sent from is still the one open.
  current: () => boolean;
  close: () => void;
  removed: () => void;
};

/**
 * removeProject sends one removal: the confirm says it is under way, then closes and reports the
 * removal, or stays open and says it was not made. A refusal that lands after the confirm was closed
 * is not shown in the next one.
 */
export async function removeProject(repository: string, steps: RemovalSteps): Promise<void> {
  steps.setStatus("removing");
  const made = await requestRemoval(repository);
  if (made) {
    steps.close();
    steps.removed();
    return;
  }
  if (steps.current()) {
    steps.setStatus("failed");
  }
}
