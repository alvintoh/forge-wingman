import { useCallback, useEffect, useRef, useState } from "react";
import { InboxContext } from "../inbox-context";
import { type Cancels, useCancels } from "./cancel-state";
import { type Merges, retainInboxRuns, useMerges } from "./merge-state";
import { type Retries, useRetries } from "./retry-state";
import { type InboxRun, isInbox } from "./run";

// The server gives up on its own read at 10 seconds, so a read still open at 15 has stalled: it
// ends in the error state and its TRY AGAIN rather than reading forever.
const READ_DEADLINE_MS = 15_000;

type InboxState = {
  status: "loading" | "error" | "ready";
  runs: InboxRun[];
  // When the list was read, so every row's age is against one clock.
  readAt: number;
  // A re-read failed while an earlier read is on screen.
  stale: boolean;
};

type InboxRead = {
  state: InboxState;
  // A read is open: the first one, or a re-read that leaves the rows on screen meanwhile.
  fetching: boolean;
  refresh: () => void;
  retry: () => void;
};

/** The inbox list, the ways to read it again, and the merges, retries and cancels made from it. */
export type Inbox = InboxRead & Merges & Retries & Cancels;

// useInboxRead reads the list. refresh re-reads in place; retry shows the loading panel again
// first, for a read that failed. A re-read skips the browser's copy: the list is cached for 30
// seconds, and a PR just merged must leave it.
function useInboxRead(): InboxRead {
  const [state, setState] = useState<InboxState>({
    status: "loading",
    runs: [],
    readAt: 0,
    stale: false,
  });
  const [attempt, setAttempt] = useState(0);
  const [fetching, setFetching] = useState(true);

  useEffect(() => {
    const controller = new AbortController();

    async function read() {
      const response = await fetch("/api/inbox", {
        signal: AbortSignal.any([controller.signal, AbortSignal.timeout(READ_DEADLINE_MS)]),
        cache: attempt === 0 ? "default" : "reload",
      });
      if (!response.ok) {
        throw new Error(`the inbox endpoint answered ${response.status}`);
      }
      const body: unknown = await response.json();
      if (!isInbox(body)) {
        throw new Error("the inbox endpoint answered no run list");
      }
      if (controller.signal.aborted) {
        return;
      }
      setState({ status: "ready", runs: body.runs, readAt: Date.now(), stale: false });
      setFetching(false);
    }

    read().catch((err: unknown) => {
      if (controller.signal.aborted) {
        return;
      }
      console.error("inboxNotRead", err);
      setState((previous) =>
        previous.status === "ready"
          ? { ...previous, stale: true }
          : { status: "error", runs: [], readAt: 0, stale: false },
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
    setState({ status: "loading", runs: [], readAt: 0, stale: false });
    setFetching(true);
    setAttempt((n) => n + 1);
  }, []);

  return { state, fetching, refresh, retry };
}

type InboxProviderProps = {
  children: React.ReactNode;
};

/**
 * InboxProvider reads the inbox for every screen inside it and holds the merges, retries and
 * cancels made from it: the menu counts the actions and the Overview lists them.
 */
export function InboxProvider({ children }: InboxProviderProps) {
  const read = useInboxRead();
  const retained = useRef(new Map<string, InboxRun>());
  const listed = read.state.status === "ready" ? read.state.runs : undefined;
  const merges = useMerges(read.refresh, listed);
  const retries = useRetries(read.refresh, merges.announce, listed);
  const cancels = useCancels(read.refresh, merges.announce, listed, merges.markMerged);
  let state = read.state;
  if (read.state.status === "ready") {
    const runs = retainInboxRuns(retained.current, read.state.runs, merges.rows);
    retained.current = new Map(runs.map((run) => [run.run, run]));
    state = { ...read.state, runs };
  }
  return (
    <InboxContext value={{ ...read, state, ...merges, ...retries, ...cancels }}>
      {children}
    </InboxContext>
  );
}
