import { useCallback, useEffect, useRef, useState } from "react";
import { postJSON } from "../post-json";
import { type InboxRun, attemptKey } from "./run";

const STORAGE_KEY = "forge-wingman.inbox.actions";
// How long an action with no outcome is remembered, before its row goes back to what the list says.
const REMEMBERED_MS = 120_000;
/** How long before it was asked for the server may have begun the list read a request is given. */
export const JOINED_READ_MS = 10_000;
// The server gives up on a merge or a retry at 30 seconds; a read asked for later than that and
// JOINED_READ_MS shows whether an action with no answer was made.
const ANSWERED_BY_MS = 45_000;
const REREAD_MS = 3_000;

const ACTION_NAMES = ["merge", "retry", "cancel", "remove"] as const;
type ActionName = (typeof ACTION_NAMES)[number];

/** Attempt is what an action is taken on: one attempt of one run, on whichever list draws it. */
export type Attempt = { run: string; attempt?: number };

// An action sent and not known to have ended: the row it was pressed on, and when.
type Remembered = { action: ActionName; run: Attempt; at: number };

/** isAttempt says a value names one attempt of a run. */
export function isAttempt(value: unknown): value is Attempt {
  return (
    typeof value === "object" &&
    value !== null &&
    "run" in value &&
    typeof value.run === "string" &&
    (!("attempt" in value) || typeof value.attempt === "number")
  );
}

function isRemembered(value: unknown): value is Remembered {
  return (
    typeof value === "object" &&
    value !== null &&
    "action" in value &&
    ACTION_NAMES.some((name) => name === value.action) &&
    "run" in value &&
    isAttempt(value.run) &&
    "at" in value &&
    typeof value.at === "number"
  );
}

// readStored lists what this tab remembers; a time ahead of the clock is no more trusted than an
// expired one, and storage the browser refuses remembers nothing.
function readStored(): Remembered[] {
  try {
    const stored: unknown = JSON.parse(window.sessionStorage.getItem(STORAGE_KEY) ?? "[]");
    const now = Date.now();
    return Array.isArray(stored)
      ? stored
          .filter(isRemembered)
          .filter((entry) => entry.at <= now && now < entry.at + REMEMBERED_MS)
      : [];
  } catch {
    return [];
  }
}

// store replaces what is remembered of one action on one attempt; no entry forgets it.
function store(action: ActionName, run: Attempt, entry?: Remembered) {
  const others = readStored().filter(
    (other) => other.action !== action || attemptKey(other.run) !== attemptKey(run),
  );
  try {
    window.sessionStorage.setItem(
      STORAGE_KEY,
      JSON.stringify(entry === undefined ? others : [...others, entry]),
    );
  } catch {
    // The action then lasts as long as the page.
  }
}

/** Actions is one kind of action on a list's rows, keyed by attemptKey. */
type Actions<S> = {
  states: Record<string, S>;
  // begin shows an action under way and remembers it; false when one already is on that attempt.
  begin: (run: Attempt, state: S, at: number) => boolean;
  show: (run: Attempt, state: S) => void;
  // end forgets the action, leaving the row with state, or with none.
  end: (run: Attempt, state?: S) => void;
};

/**
 * useActions holds what each row shows for one kind of action, and remembers in the tab those under
 * way, so a reload finds them.
 */
export function useActions<S>(action: ActionName): Actions<S> {
  const [states, setStates] = useState<Record<string, S>>({});
  const open = useRef(new Set<string>());

  const show = useCallback((run: Attempt, state: S) => {
    setStates((previous) => ({ ...previous, [attemptKey(run)]: state }));
  }, []);

  const begin = useCallback(
    (run: Attempt, state: S, at: number) => {
      if (open.current.has(attemptKey(run))) {
        return false;
      }
      open.current.add(attemptKey(run));
      store(action, run, { action, run, at });
      show(run, state);
      return true;
    },
    [action, show],
  );

  const end = useCallback(
    (run: Attempt, state?: S) => {
      const key = attemptKey(run);
      open.current.delete(key);
      store(action, run);
      setStates((previous) => {
        const rest = { ...previous };
        delete rest[key];
        return state === undefined ? rest : { ...rest, [key]: state };
      });
    },
    [action],
  );

  return { states, begin, show, end };
}

/**
 * useResumed hands resume each action of a kind the last page left under way, where isRow says its
 * run is one of the list's rows. resume learns the outcome by reading: nothing here sends an action a
 * second time.
 */
export function useResumed<R extends Attempt>(
  action: ActionName,
  isRow: (run: unknown) => run is R,
  resume: (run: R, at: number) => void,
) {
  useEffect(() => {
    for (const { run, at } of readStored().filter((entry) => entry.action === action)) {
      if (isRow(run)) {
        resume(run, at);
      }
    }
  }, [action, isRow, resume]);
}

/**
 * sendAction posts an action on run. The request outlives the page, so leaving it never cuts a
 * merge short on the server. Null is no answer: the request was lost, or none came in time.
 */
export async function sendAction(
  run: Attempt,
  action: ActionName,
  body: Record<string, unknown>,
): Promise<Response | null> {
  try {
    return await postJSON(
      `/api/runs/${encodeURIComponent(run.run)}/${action}`,
      body,
      AbortSignal.timeout(ANSWERED_BY_MS),
      true,
    );
  } catch (err: unknown) {
    console.error("actionNotAnswered", action, err);
    return null;
  }
}

/**
 * What the list says of an action: the attempt left it, is still listed, or nothing within the time
 * an action is remembered.
 */
type Fate = "left" | "listed" | "unknown";

/** When the action was sent, and the time a read must be asked after for "listed" to be its answer. */
export type Sent = { at: number; settledBy: number };

/**
 * FateOf reads the list again until it tells what became of an action on run. A row that vouches
 * refuses does not count as listed: it says nothing of the action.
 */
export type FateOf<R extends Attempt = InboxRun> = (
  run: Attempt,
  sent: Sent,
  vouches?: (listed: R) => boolean,
) => Promise<Fate>;

/** unanswered is an action with no answer: a read tells its fate once no server works on it. */
export function unanswered(at: number): Sent {
  return { at, settledBy: at + ANSWERED_BY_MS };
}

/** answered is one the server answered just now, so a read asked for after wait tells its fate. */
export function answered(at: number, wait = 0): Sent {
  return { at, settledBy: Date.now() + wait };
}

/** leaving is one that was made, whose attempt only has to leave the list. */
export function leaving(at: number): Sent {
  return { at, settledBy: Infinity };
}

type ListRead<R> = {
  state: { status: string; runs: R[]; askedAt: number };
  fetching: boolean;
  refresh: () => void;
};

type Waiter<R> = Sent & {
  key: string;
  vouches: ((listed: R) => boolean) | undefined;
  tell: (fate: Fate) => void;
};

/** useFates answers FateOf from the list's own reads, repeated while an action waits on one. */
export function useFates<R extends Attempt>({ state, fetching, refresh }: ListRead<R>): FateOf<R> {
  const waiters = useRef(new Set<Waiter<R>>());

  useEffect(() => {
    if (fetching) {
      return;
    }
    if (state.status === "ready") {
      const listed = new Map(state.runs.map((run) => [attemptKey(run), run]));
      for (const { key, settledBy, vouches, tell } of waiters.current) {
        const run = listed.get(key);
        if (run === undefined) {
          tell("left");
        } else if (state.askedAt >= settledBy && vouches?.(run) !== false) {
          tell("listed");
        }
      }
    }
    if (waiters.current.size === 0) {
      return;
    }
    const timer = setTimeout(refresh, REREAD_MS);
    return () => clearTimeout(timer);
  }, [state, fetching, refresh]);

  return useCallback(
    (run, { at, settledBy }, vouches) =>
      new Promise((resolve) => {
        const waiter: Waiter<R> = {
          key: attemptKey(run),
          at,
          settledBy,
          vouches,
          tell: (fate) => {
            clearTimeout(expiry);
            waiters.current.delete(waiter);
            resolve(fate);
          },
        };
        const expiry = setTimeout(() => waiter.tell("unknown"), at + REMEMBERED_MS - Date.now());
        waiters.current.add(waiter);
        refresh();
      }),
    [refresh],
  );
}
