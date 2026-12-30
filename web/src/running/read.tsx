import { useCallback, useEffect, useRef, useState } from "react";
import { postJSON } from "../post-json";
import {
  isRunning,
  type RemovedRun,
  type RunRemoveState,
  type RunningRun,
} from "./run";

// The running endpoint sets no read deadline of its own, so a read still open at 15 seconds has
// stalled: it ends in the error state and its TRY AGAIN rather than reading forever.
const READ_DEADLINE_MS = 15_000;

// How long a removal request sent from this tab is remembered, in case the page is reloaded before
// the surface answers.
const REMEMBER_MS = 120_000;
const STORAGE_KEY = "forge-wingman.running.removals";
// How often a re-read runs while a row says Removing, so the row leaves once the dispatcher frees it.
const REMOVING_POLL_MS = 5_000;
const ANSWERED_BY_MS = 45_000;

export type RunningState = {
  status: "loading" | "error" | "ready";
  runs: RunningRun[];
  // Runs recently taken off the list, named under the heading.
  removed: RemovedRun[];
  // When the list was read, so every bar measures one clock.
  readAt: number;
  // A re-read failed while an earlier read is on screen.
  stale: boolean;
};

export type RunningRead = {
  state: RunningState;
  // A read is open: the first one, or a re-read that leaves the rows on screen meanwhile.
  fetching: boolean;
  refresh: () => void;
  retry: () => void;
  // A removal this tab asked for that the server has not yet reflected in its read.
  pendingRemove: Record<string, RunRemoveState>;
  removeRun: (run: RunningRun) => void;
};

type RememberedRemoval = { run: string; ticket: string; at: number };

function isRememberedRemoval(value: unknown): value is RememberedRemoval {
  return (
    typeof value === "object" &&
    value !== null &&
    "run" in value &&
    typeof value.run === "string" &&
    "ticket" in value &&
    typeof value.ticket === "string" &&
    "at" in value &&
    typeof value.at === "number"
  );
}

function readRemembered(): RememberedRemoval[] {
  try {
    if (typeof window === "undefined") {
      return [];
    }
    const stored: unknown = JSON.parse(window.sessionStorage.getItem(STORAGE_KEY) ?? "[]");
    const now = Date.now();
    return Array.isArray(stored)
      ? stored
          .filter(isRememberedRemoval)
          .filter((entry) => entry.at <= now && now < entry.at + REMEMBER_MS)
      : [];
  } catch {
    return [];
  }
}

function writeRemembered(entries: RememberedRemoval[]): void {
  try {
    if (typeof window !== "undefined") {
      window.sessionStorage.setItem(STORAGE_KEY, JSON.stringify(entries));
    }
  } catch {
    // The removal lasts as long as the page.
  }
}

function rememberRemoval(entry: RememberedRemoval): void {
  writeRemembered([...readRemembered().filter((other) => other.run !== entry.run), entry]);
}

function forgetRemoval(run: string): void {
  writeRemembered(readRemembered().filter((entry) => entry.run !== run));
}

async function postRemoval(run: RunningRun): Promise<Response | null> {
  try {
    return await postJSON(
      `/api/runs/${encodeURIComponent(run.run)}/remove`,
      {},
      AbortSignal.timeout(ANSWERED_BY_MS),
      true,
    );
  } catch (err: unknown) {
    console.error("removalNotAnswered", err);
    return null;
  }
}

/**
 * useRunning reads the runs in flight and sends the owner's requests to remove them. refresh
 * re-reads in place; retry shows the loading panel again first, for a read that failed.
 */
export function useRunning(): RunningRead {
  const [state, setState] = useState<RunningState>({
    status: "loading",
    runs: [],
    removed: [],
    readAt: 0,
    stale: false,
  });
  const [attempt, setAttempt] = useState(0);
  const [fetching, setFetching] = useState(true);
  const [pendingRemove, setPendingRemove] = useState<Record<string, RunRemoveState>>({});
  const open = useRef(new Set<string>());
  const resumed = useRef(new Set<string>());

  const refresh = useCallback(() => {
    setFetching(true);
    setAttempt((n) => n + 1);
  }, []);
  const retry = useCallback(() => {
    setState({ status: "loading", runs: [], removed: [], readAt: 0, stale: false });
    setFetching(true);
    setAttempt((n) => n + 1);
  }, []);

  const removeRun = useCallback(
    (run: RunningRun) => {
      const key = run.run;
      if (open.current.has(key)) {
        return;
      }
      open.current.add(key);
      resumed.current.add(key);
      rememberRemoval({ run: key, ticket: run.ticket, at: Date.now() });
      setPendingRemove((previous) => ({ ...previous, [key]: "removing" }));
      void postRemoval(run).then((response) => {
        open.current.delete(key);
        if (response !== null && response.ok) {
          forgetRemoval(key);
          refresh();
          return;
        }
        if (response !== null) {
          forgetRemoval(key);
          console.error("removalNotRecorded", key, response.status);
        }
        setPendingRemove((previous) => ({ ...previous, [key]: "failed" }));
        refresh();
      });
    },
    [refresh],
  );

  useEffect(() => {
    const controller = new AbortController();

    async function read() {
      const response = await fetch("/api/running", {
        signal: AbortSignal.any([controller.signal, AbortSignal.timeout(READ_DEADLINE_MS)]),
      });
      if (!response.ok) {
        throw new Error(`the running endpoint answered ${response.status}`);
      }
      const body: unknown = await response.json();
      if (!isRunning(body)) {
        throw new Error("the running endpoint answered no run list");
      }
      if (controller.signal.aborted) {
        return;
      }
      const runs = body.runs;
      setState({
        status: "ready",
        runs,
        removed: body.removed ?? [],
        readAt: Date.now(),
        stale: false,
      });
      setFetching(false);
      setPendingRemove((previous) => {
        let changed = false;
        const next = { ...previous };
        for (const key of Object.keys(previous)) {
          const run = runs.find((candidate) => candidate.run === key);
          if (run === undefined || run.remove !== undefined) {
            delete next[key];
            changed = true;
          }
        }
        return changed ? next : previous;
      });
      for (const entry of readRemembered()) {
        const run = runs.find((candidate) => candidate.run === entry.run);
        if (run === undefined || run.remove !== undefined) {
          forgetRemoval(entry.run);
          continue;
        }
        if (!resumed.current.has(entry.run)) {
          resumed.current.add(entry.run);
          removeRun(run);
        }
      }
    }

    read().catch((err: unknown) => {
      if (controller.signal.aborted) {
        return;
      }
      console.error("runningNotRead", err);
      setState((previous) =>
        previous.status === "ready"
          ? { ...previous, stale: true }
          : { status: "error", runs: [], removed: [], readAt: 0, stale: false },
      );
      setFetching(false);
    });

    return () => controller.abort();
  }, [attempt, removeRun]);

  const removing = state.runs.some(
    (run) => pendingRemove[run.run] === "removing" || run.remove === "removing",
  );
  useEffect(() => {
    if (state.status !== "ready" || !removing) {
      return;
    }
    const timer = setTimeout(refresh, REMOVING_POLL_MS);
    return () => clearTimeout(timer);
  }, [removing, state.readAt, state.status, refresh]);

  return { state, fetching, refresh, retry, pendingRemove, removeRun };
}
