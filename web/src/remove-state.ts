import { postJSON } from "./post-json";
import { displayName, type Project } from "./project-list";

const LEAVES = "It leaves this list and the dispatcher stops taking its tickets.";
const UNTOUCHED =
  "Nothing changes in Linear or on GitHub: its tickets, repository and pull requests stay as they are.";
const AGAIN = "You can add it again later.";
export const NOT_REMOVED = "The removal was not made. Nothing changed; try again.";

/** removedWords is the status line a removal leaves under the Projects modal's title. */
export function removedWords(name: string): string {
  return `${name} was removed.`;
}

function queuedTickets(n: number): string {
  return n === 1 ? "1 queued ticket" : `${n} queued tickets`;
}

/**
 * removalWords is the confirm's paragraph for project: what removal does, what happens to the work
 * in flight and queued, with the project's own counts, and what it leaves alone. The queued tickets
 * are the project's queued runs (`queue.held`), which the dispatcher holds once it is removed,
 * whether it is running or stopped; adding a stopped one back starts it unpaused, which the
 * paragraph says.
 */
export function removalWords({ paused, queue }: Project): string {
  const flight = queue.in_flight;
  const queued = queue.held;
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
  // Called once the removal is made, with whether the confirm was still open: closed by the owner
  // first, focus is wherever they took it and stays there.
  removed: (stillOpen: boolean) => void;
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
    const stillOpen = steps.current();
    steps.close();
    steps.removed(stillOpen);
    return;
  }
  if (steps.current()) {
    steps.setStatus("failed");
  }
}

/** A project removed from the page, and the read of the list it was removed from. */
export type Removal = { repository: string; readAt: number };

/**
 * shownProjects is the list less a removed project, while the read on screen is the one it was
 * removed from; a newer read already leaves it out, or lists it again because it was added back.
 */
export function shownProjects(
  projects: Project[],
  removal: Removal | null,
  readAt: number,
): Project[] {
  if (removal === null || removal.readAt !== readAt) {
    return projects;
  }
  return projects.filter((p) => p.repository !== removal.repository);
}

/** The projects a read lists, less one a removal hides, and the count See all names. */
export type Listed = { projects: Project[]; total: number };

/**
 * listedAfterRemoval is what the Overview's card and the Projects modal list: the read less a project
 * removed from it, and the listed total less that project.
 */
export function listedAfterRemoval(
  read: { projects: Project[]; total: number; readAt: number },
  removal: Removal | null,
): Listed {
  const projects = shownProjects(read.projects, removal, read.readAt);
  return { projects, total: read.total - (read.projects.length - projects.length) };
}

/** What the Projects modal does once a project is removed. */
export type Settled = { removal: Removal; words: string; focusHeading: boolean };

/**
 * settleRemoval hides repository from the latest read on screen and words the status line with its
 * name there. Focus goes to the modal's title, since the removed section is gone, only while the
 * confirm was still open.
 */
export function settleRemoval(
  repository: string,
  latest: { projects: readonly Project[]; readAt: number },
  stillOpen: boolean,
): Settled {
  return {
    removal: { repository, readAt: latest.readAt },
    words: removedWords(displayName(repository, latest.projects)),
    focusHeading: stillOpen,
  };
}
