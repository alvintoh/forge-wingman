import { useCallback, useEffect, useState } from "react";
import { useFates } from "../inbox/remembered";
import { type Removals, useRemovals } from "./removals";
import { type RemovedRun, type RunningRun, isRunning, removedRuns } from "./run";

// The running endpoint sets no read deadline of its own, so a read still open at 15 seconds has
// stalled: it ends in the error state and its TRY AGAIN rather than reading forever.
const READ_DEADLINE_MS = 15_000;
// How often the list is read again while a row on it is being removed, so the row leaves by itself.
const REMOVING_REREAD_MS = 10_000;

export type RunningState = {
  status: "loading" | "error" | "ready";
  runs: RunningRun[];
  // The runs that lately left the list because the owner asked.
  removed: RemovedRun[];
  // When the list was read, so every bar measures one clock.
  readAt: number;
  // When that read was asked for, which is what it can vouch for.
  askedAt: number;
  // A re-read failed while an earlier read is on screen.
  stale: boolean;
};

export type RunningRead = Removals & {
  state: RunningState;
  // A read is open: the first one, or a re-read that leaves the rows on screen meanwhile.
  fetching: boolean;
  refresh: () => void;
  retry: () => void;
};

const NOT_READ = { runs: [], removed: [], readAt: 0, askedAt: 0, stale: false };

/**
 * useRunning reads the runs in flight and removes one. refresh re-reads in place; retry shows the
 * loading panel again first, for a read that failed.
 */
export function useRunning(): RunningRead {
  const [state, setState] = useState<RunningState>({ status: "loading", ...NOT_READ });
  const [attempt, setAttempt] = useState(0);
  const [fetching, setFetching] = useState(true);

  useEffect(() => {
    const controller = new AbortController();

    async function read() {
      const askedAt = Date.now();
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
      setState({
        status: "ready",
        runs: body.runs,
        removed: removedRuns(body),
        readAt: Date.now(),
        askedAt,
        stale: false,
      });
      setFetching(false);
    }

    read().catch((err: unknown) => {
      if (controller.signal.aborted) {
        return;
      }
      console.error("runningNotRead", err);
      setState((previous) =>
        previous.status === "ready"
          ? { ...previous, stale: true }
          : { status: "error", ...NOT_READ },
      );
      setFetching(false);
    });

    return () => controller.abort();
  }, [attempt]);

  const refresh = useCallback(() => {
    setFetching(true);
    setAttempt((n) => n + 1);
  }, []);
  const retry = useCallback(() => {
    setState({ status: "loading", ...NOT_READ });
    setFetching(true);
    setAttempt((n) => n + 1);
  }, []);

  const fateOf = useFates({ state, fetching, refresh });
  const removals = useRemovals(fateOf, refresh);

  const removing = state.runs.some((run) => run.removal === "removing");
  useEffect(() => {
    if (!removing || fetching) {
      return;
    }
    const timer = setTimeout(refresh, REMOVING_REREAD_MS);
    return () => clearTimeout(timer);
  }, [removing, fetching, refresh]);

  return { state, fetching, refresh, retry, ...removals };
}
