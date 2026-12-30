import { useCallback, useEffect, useRef } from "react";
import { postJSON } from "../post-json";
import { REMEMBER_MS, useRemembered } from "./merge-state";
import type { InboxRun } from "./run";

const CANCEL_KEY = "forge-wingman.inbox.cancels";

/** What a row shows while its cancel is under way, once it is made, or why it did not go through. */
export type CancelState =
  | { status: "sending" }
  | { status: "cancelled" }
  | { status: "failed"; words: string };

// What the surface answered a cancel with.
type CancelOutcome =
  | { status: "cancelled" }
  | { status: "already-cancelled" }
  | { status: "already-merged" }
  | { status: "failed"; words: string; retry: boolean };

// A cancel that did not go through: the words the row says, and whether sending it again could
// change the answer.
type Failure = { words: string; retry: boolean };

type CancelTarget = { run: string; ticket: string; repo: string; attempt?: number };

function isAnswer(body: unknown): body is { status: string } {
  if (typeof body !== "object" || body === null) {
    return false;
  }
  return "status" in body && typeof body.status === "string";
}

// failureOf words a cancel that did not go through: 401 a request that lost its sign-in, 404 a run
// no longer listed, 409 one that neither waits on the owner nor has stopped for it, 503 a surface
// with no run store, 500 a write it could not make, and the rest the surface refusing it. retry
// says whether sending it again can change the answer.
function failureOf(response: Response): Failure {
  if (response.status === 401) {
    return { words: "You are not signed in.", retry: false };
  }
  if (response.status === 404) {
    return { words: "The run is no longer listed.", retry: false };
  }
  if (response.status === 409) {
    return { words: "The run is no longer waiting on you.", retry: false };
  }
  if (response.status === 503) {
    return { words: "Cancelling is not set up on this surface.", retry: false };
  }
  if (response.status === 500) {
    return { words: "The surface could not record it. Try again.", retry: true };
  }
  return { words: "The surface refused it. Try again.", retry: true };
}

// sendCancel asks the surface to cancel run, as the owner it is signed in as. A run already cancelled
// or merged is answered as such rather than cancelled twice.
async function sendCancel(run: CancelTarget, signal?: AbortSignal): Promise<CancelOutcome> {
  let response: Response;
  try {
    response = await postJSON(`/api/runs/${encodeURIComponent(run.run)}/cancel`, {}, signal);
  } catch (err: unknown) {
    if (signal?.aborted !== true) {
      console.error("cancelNotSent", err);
    }
    return { status: "failed", words: "The request did not reach the surface.", retry: true };
  }
  if (!response.ok) {
    return { status: "failed", ...failureOf(response) };
  }
  const body: unknown = await response.json().catch(() => null);
  const status = isAnswer(body) ? body.status : "";
  // Only what the endpoint documents counts. An answer nothing here knows is a
  // failure, so a row never reports a cancel that may not have happened.
  switch (status) {
    case "cancelled":
      return { status: "cancelled" };
    case "already-cancelled":
      return { status: "already-cancelled" };
    case "already-merged":
      return { status: "already-merged" };
    default:
      return { status: "failed", words: "The answer could not be read.", retry: true };
  }
}

// announcementOf is what the live region tells a cancel: the cancel made, the answer that the run was
// already cancelled or merged, or why it did not go through.
function announcementOf(run: CancelTarget, outcome: CancelOutcome): string {
  const where = `${run.ticket} in ${run.repo}`;
  switch (outcome.status) {
    case "cancelled":
      return `Cancelled ${where}.`;
    case "already-cancelled":
      return `${where} was already cancelled.`;
    case "already-merged":
      return `${where} was already merged.`;
    default:
      return `${where} was not cancelled. ${outcome.words}`;
  }
}

/** cancelKey is where a run's cancel state is kept: its own attempt's, never an earlier one's. */
export function cancelKey(run: { run: string; attempt?: number }): string {
  return `${run.run}#${run.attempt ?? 0}`;
}

/** isCancelHeld is a cancel that is out or made, so its row takes no action until it leaves. */
export function isCancelHeld(state: CancelState | undefined): boolean {
  return state?.status === "sending" || state?.status === "cancelled";
}

type CancelEntry = {
  state: CancelState;
  expiresAt: number;
  run: string;
  attempt: number;
  ticket: string;
  repo: string;
};

function isCancelState(value: unknown): value is CancelState {
  if (typeof value !== "object" || value === null) {
    return false;
  }
  const state = value as Record<string, unknown>;
  if (state.status === "sending" || state.status === "cancelled") {
    return true;
  }
  return state.status === "failed" && typeof state.words === "string";
}

function isCancelEntry(value: unknown): value is CancelEntry {
  if (typeof value !== "object" || value === null) {
    return false;
  }
  const entry = value as Record<string, unknown>;
  return (
    isCancelState(entry.state) &&
    typeof entry.expiresAt === "number" &&
    Number.isFinite(entry.expiresAt) &&
    typeof entry.run === "string" &&
    typeof entry.attempt === "number" &&
    Number.isInteger(entry.attempt) &&
    typeof entry.ticket === "string" &&
    typeof entry.repo === "string"
  );
}

export type Cancels = {
  // Each row's cancel in flight, made or refused, keyed by cancelKey, so a response only ever writes
  // its own row.
  cancels: Record<string, CancelState>;
  cancel: (run: InboxRun) => Promise<void>;
};

// useCancels holds the cancels made from the list beside the read itself, remembering a cancel in
// flight and one made across page changes. announce is the live region merges and retries use as
// well. runs, when given, is the last inbox read: a remembered cancel is dropped once that read no
// longer lists its run on the attempt it was sent for. onAlreadyMerged, when given, marks the row
// merged when the cancel finds its PR already merged.
export function useCancels(
  refresh: () => void,
  announce: (words: string) => void,
  runs?: readonly InboxRun[],
  onAlreadyMerged?: (run: CancelTarget) => void,
): Cancels {
  const remembered = useRemembered<CancelEntry>({
    key: CANCEL_KEY,
    isEntry: isCancelEntry,
  });
  const { entries, states: cancels, active, put, drop, forget, scheduleExpiry, begin } = remembered;
  const refreshRef = useRef(refresh);
  refreshRef.current = refresh;
  const announceRef = useRef(announce);
  announceRef.current = announce;
  const alreadyMergedRef = useRef(onAlreadyMerged);
  alreadyMergedRef.current = onAlreadyMerged;

  const putEntry = (
    key: string,
    state: CancelState,
    meta: {
      expiresAt?: number;
      run: string;
      attempt: number;
      ticket: string;
      repo: string;
    },
  ) => {
    put(key, {
      state,
      expiresAt: meta.expiresAt ?? Date.now() + REMEMBER_MS,
      run: meta.run,
      attempt: meta.attempt,
      ticket: meta.ticket,
      repo: meta.repo,
    });
  };

  const startCancel = async (
    target: CancelTarget,
    options: { expiresAt?: number } = {},
  ): Promise<void> => {
    const key = cancelKey(target);
    const call = begin(key);
    if (call === null) {
      return;
    }
    const attempt = target.attempt ?? 0;
    putEntry(
      key,
      { status: "sending" },
      {
        run: target.run,
        attempt,
        ticket: target.ticket,
        repo: target.repo,
        expiresAt: options.expiresAt,
      },
    );
    try {
      const outcome = await sendCancel(target, call.controller.signal);
      if (!call.isCurrent()) {
        return;
      }
      announceRef.current(announcementOf(target, outcome));
      if (outcome.status === "failed") {
        putEntry(
          key,
          { status: "failed", words: outcome.words },
          {
            run: target.run,
            attempt,
            ticket: target.ticket,
            repo: target.repo,
          },
        );
        if (!outcome.retry) {
          refreshRef.current();
        }
        return;
      }
      if (outcome.status === "already-merged") {
        drop(key);
        if (alreadyMergedRef.current === undefined) {
          refreshRef.current();
        } else {
          alreadyMergedRef.current(target);
        }
        return;
      }
      putEntry(
        key,
        { status: "cancelled" },
        {
          run: target.run,
          attempt,
          ticket: target.ticket,
          repo: target.repo,
        },
      );
      refreshRef.current();
    } finally {
      call.finish();
    }
  };

  const cancel = useCallback((run: InboxRun) => startCancel(run), []);

  useEffect(() => {
    if (runs === undefined) {
      return;
    }
    const listed = new Map(runs.map((run) => [run.run, run]));
    for (const [key, entry] of Object.entries(entries.current)) {
      const listedRun = listed.get(entry.run);
      const matches = listedRun !== undefined && (listedRun.attempt ?? 0) === entry.attempt;
      if (!matches) {
        if (entry.state.status === "sending" && active.current.has(key)) {
          continue;
        }
        forget(key);
        continue;
      }
      scheduleExpiry(key);
      if (entry.state.status === "sending" && !active.current.has(key)) {
        // Resume only while the list still shows the run on the attempt the cancel was sent for.
        void startCancel(
          {
            run: entry.run,
            ticket: entry.ticket,
            repo: entry.repo,
            attempt: entry.attempt,
          },
          { expiresAt: entry.expiresAt },
        );
      }
    }
  }, [runs]);

  return { cancels, cancel };
}
