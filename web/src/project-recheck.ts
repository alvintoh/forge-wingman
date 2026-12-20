import { useCallback, useEffect, useState } from "react";
import { postJSON } from "./post-json";
import type { Project, ProjectsState } from "./project-list";
import { REACH_CHECKING, REACH_REACHABLE } from "./project-view";

// While the dispatcher re-checks, the projects are read again this often, for at most the cap.
export const RECHECK_POLL_MS = 20_000;
export const RECHECK_CAP_MS = 5 * 60_000;

/** Recheck is a re-check in flight: the projects it covers, when the wake was asked for, and when it was pressed. */
export type Recheck = {
  repositories: readonly string[];
  // The wake the dispatcher answers, or "" while the recheck request is open.
  wakeAt: string;
  startedAt: number;
};

/**
 * recheckFor is the recheck a press starts: one covering every project whose reach is anything but
 * reachable, or null when all are reachable or a recheck is already in flight.
 */
export function recheckFor(
  projects: readonly Project[],
  inFlight: Recheck | null,
  now: number,
): Recheck | null {
  const repositories = projects
    .filter((p) => p.reach.status !== REACH_REACHABLE)
    .map((p) => p.repository);
  if (inFlight !== null || repositories.length === 0) {
    return null;
  }
  return { repositories, wakeAt: "", startedAt: now };
}

/** recheckWakeAt reads the recheck's answer: the wake to wait for, or null when there is nothing to wait for. */
export function recheckWakeAt(ok: boolean, body: unknown): string | null {
  if (!ok || typeof body !== "object" || body === null) {
    return null;
  }
  const woke = "woke" in body && body.woke === true;
  const pending = "pending" in body && body.pending === true;
  if (!woke && !pending) {
    return null;
  }
  return "wake_at" in body && typeof body.wake_at === "string" ? body.wake_at : null;
}

/** recheckAnswered tells whether every project a recheck covers was checked after its wake. */
export function recheckAnswered(projects: readonly Project[], recheck: Recheck): boolean {
  if (recheck.wakeAt === "") {
    return false;
  }
  const wake = Date.parse(recheck.wakeAt);
  return recheck.repositories.every((repository) => {
    const project = projects.find((p) => p.repository === repository);
    const checked = project?.reach.checked_at;
    return project === undefined || (checked !== undefined && Date.parse(checked) > wake);
  });
}

/** capLeft is how long a recheck may still wait for its answer, in milliseconds; none is left at 0. */
export function capLeft(recheck: Recheck, now: number): number {
  return Math.max(0, recheck.startedAt + RECHECK_CAP_MS - now);
}

/** checkingView draws each project a recheck covers as CHECKING in place of its reach. */
export function checkingView(state: ProjectsState, recheck: Recheck | null): ProjectsState {
  if (recheck === null) {
    return state;
  }
  return {
    ...state,
    projects: state.projects.map((p) =>
      recheck.repositories.includes(p.repository)
        ? { ...p, reach: { ...p.reach, status: REACH_CHECKING } }
        : p,
    ),
  };
}

type RecheckHook = { recheck: Recheck | null; start: () => void };

/**
 * useRecheck asks the dispatcher to re-check the unreachable projects on screen, then reads the list
 * every 20 seconds until each was checked after the wake, or for 5 minutes. A failed or declined
 * recheck ends the wait and leaves the projects as they were.
 */
export function useRecheck(state: ProjectsState, reread: () => void): RecheckHook {
  const [asked, setAsked] = useState<Recheck | null>(null);
  // A recheck stays in flight until a read shows it answered, or the cap clears it.
  const recheck = asked !== null && !recheckAnswered(state.projects, asked) ? asked : null;

  const start = useCallback(() => {
    const next = recheckFor(state.projects, recheck, Date.now());
    if (next === null) {
      return;
    }
    setAsked(next);
    (async () => {
      const response = await postJSON("/api/projects/recheck", {});
      const body: unknown = response.ok ? await response.json() : null;
      if (!response.ok) {
        console.error("projectsNotRechecked", response.status);
      }
      const wakeAt = recheckWakeAt(response.ok, body);
      setAsked((r) => (r !== next ? r : wakeAt === null ? null : { ...r, wakeAt }));
    })().catch((err: unknown) => {
      console.error("projectsNotRechecked", err);
      setAsked((r) => (r === next ? null : r));
    });
  }, [state.projects, recheck]);

  const waiting = recheck !== null && recheck.wakeAt !== "";
  useEffect(() => {
    if (!waiting) {
      return;
    }
    const timer = setInterval(reread, RECHECK_POLL_MS);
    return () => clearInterval(timer);
  }, [waiting, reread]);

  useEffect(() => {
    if (asked === null) {
      return;
    }
    const timer = setTimeout(
      () => setAsked((r) => (r === asked ? null : r)),
      capLeft(asked, Date.now()),
    );
    return () => clearTimeout(timer);
  }, [asked]);

  return { recheck, start };
}
