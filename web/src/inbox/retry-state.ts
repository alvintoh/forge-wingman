import { useCallback, useEffect, useRef } from "react";
import { postJSON } from "../post-json";
import { REMEMBER_MS, isRefusal, useRemembered } from "./merge-state";
import type { InboxRun } from "./run";

const RETRY_KEY = "forge-wingman.inbox.retries";

// Why a retry the server refused with 409 (or 503) cannot go ahead; sending it again cannot change them.
const refusalWords: Record<string, string> = {
  cancelled: "This run was cancelled.",
  "attempt-moved": "This run changed since you opened it. Close and reopen it.",
  "in-flight": "This run is running again.",
  waiting: "This run is waiting on a decision.",
  "already-queued": "This run is already queued.",
  abandoned: "This run was abandoned and needs an operator's requeue.",
  merged: "Its pull request is already merged.",
  "no-changes": "This run made no changes, so a note would not change it.",
  "pr-ready": "Its pull request is ready: merge it instead.",
  "pr-merged": "Its pull request is already merged.",
  "pr-closed": "Its pull request is closed.",
  "no-pull-request": "This run's pull request could not be matched to it.",
  "no-merge-token": "Retrying a run with a pull request is not set up on this surface.",
};

const REFUSED_WORDS = "The retry was refused.";
const NOT_SENT_WORDS = "The retry could not be sent. Your note is kept.";

// failureOf words a retry that was not queued.
async function failureOf(response: Response): Promise<string> {
  if (response.status !== 409 && response.status !== 503) {
    return NOT_SENT_WORDS;
  }
  const body: unknown = await response.json().catch(() => null);
  if (isRefusal(body)) {
    return refusalWords[body.reason] ?? REFUSED_WORDS;
  }
  return response.status === 409 ? REFUSED_WORDS : NOT_SENT_WORDS;
}

// What a row's open retry dialog shows besides its note.
export type RetryState = { status: "sending" } | { status: "failed"; words: string };

type RetryEntry = {
  state: RetryState;
  expiresAt: number;
  note: string;
  attempt: number;
  ticket: string;
  repo: string;
};

function isRetryState(value: unknown): value is RetryState {
  if (typeof value !== "object" || value === null) {
    return false;
  }
  const state = value as Record<string, unknown>;
  if (state.status === "sending") {
    return true;
  }
  return state.status === "failed" && typeof state.words === "string";
}

function isRetryEntry(value: unknown): value is RetryEntry {
  if (typeof value !== "object" || value === null) {
    return false;
  }
  const entry = value as Record<string, unknown>;
  return (
    isRetryState(entry.state) &&
    typeof entry.expiresAt === "number" &&
    Number.isFinite(entry.expiresAt) &&
    typeof entry.note === "string" &&
    typeof entry.attempt === "number" &&
    Number.isInteger(entry.attempt) &&
    typeof entry.ticket === "string" &&
    typeof entry.repo === "string"
  );
}

function draftsOf(entries: Record<string, RetryEntry>): Map<string, string> {
  const drafts = new Map<string, string>();
  for (const [id, entry] of Object.entries(entries)) {
    drafts.set(id, entry.note);
  }
  return drafts;
}

type RetryTarget = { run: string; ticket: string; repo: string; attempt?: number };

export type Retries = {
  // Each row's retry in flight or refused, keyed by run, so a response only ever writes its own row.
  retries: Record<string, RetryState>;
  // The note typed for a run and not sent. It lives in the provider, so closing the dialog or the
  // Overview keeps it. A note sent with a retry, including one whose retry failed, is remembered
  // with it for up to two minutes so a page change can finish or show it. A note only typed and
  // never sent is not stored.
  draftOf: (run: string) => string;
  setDraft: (run: string, note: string) => void;
  // Opening a row's dialog clears the words of an earlier refusal, keeping its note.
  clearRetryFailure: (run: InboxRun) => void;
  // sendRetry resolves true when the server queued the run again.
  sendRetry: (run: InboxRun, note: string) => Promise<boolean>;
};

// useRetries holds the retries made from the list beside the read itself, and the notes typed for
// them, remembering retries across page changes. announce is the live region merges use as well.
// runs, when given, is the last inbox read: a remembered retry is dropped once that read no longer
// lists its run on the attempt it was sent from.
export function useRetries(
  refresh: () => void,
  announce: (words: string) => void,
  runs?: readonly InboxRun[],
): Retries {
  const failures = useRef(new Map<string, string>());
  const remembered = useRemembered<RetryEntry>({
    key: RETRY_KEY,
    isEntry: isRetryEntry,
    onRemoved: (id) => failures.current.delete(id),
  });
  const { entries, states: retries, active, put, drop, forget, scheduleExpiry, begin } = remembered;
  const drafts = useRef<Map<string, string>>(draftsOf(entries.current));
  const refreshRef = useRef(refresh);
  refreshRef.current = refresh;
  const announceRef = useRef(announce);
  announceRef.current = announce;

  const putEntry = (
    id: string,
    state: RetryState,
    meta: {
      note: string;
      attempt: number;
      ticket: string;
      repo: string;
      expiresAt?: number;
    },
  ) => {
    put(id, {
      state,
      expiresAt: meta.expiresAt ?? Date.now() + REMEMBER_MS,
      note: meta.note,
      attempt: meta.attempt,
      ticket: meta.ticket,
      repo: meta.repo,
    });
  };

  const draftOf = useCallback((run: string) => drafts.current.get(run) ?? "", []);
  const setDraft = useCallback((run: string, note: string) => {
    drafts.current.set(run, note);
  }, []);

  const clearRetryFailure = useCallback((run: InboxRun) => {
    if (entries.current[run.run]?.state.status !== "failed") {
      return;
    }
    forget(run.run);
  }, []);

  const startRetry = async (
    target: RetryTarget,
    note: string,
    options: { expiresAt?: number; resumed?: boolean } = {},
  ): Promise<boolean> => {
    const id = target.run;
    const call = begin(id);
    if (call === null) {
      return false;
    }
    const attempt = target.attempt ?? 0;
    failures.current.delete(id);
    drafts.current.set(id, note);
    putEntry(
      id,
      { status: "sending" },
      {
        note,
        attempt,
        ticket: target.ticket,
        repo: target.repo,
        expiresAt: options.expiresAt,
      },
    );
    try {
      const response = await postJSON(
        `/api/runs/${encodeURIComponent(id)}/retry`,
        { note, expected_attempt: attempt },
        call.controller.signal,
      );
      if (!call.isCurrent()) {
        return false;
      }
      if (response.ok) {
        drafts.current.delete(id);
        drop(id);
        announceRef.current(`Retry queued for ${target.ticket} in ${target.repo}.`);
        refreshRef.current();
        return true;
      }
      const words = await failureOf(response);
      if (!call.isCurrent()) {
        return false;
      }
      if (options.resumed === true) {
        failures.current.set(id, words);
        refreshRef.current();
        return false;
      }
      putEntry(
        id,
        { status: "failed", words },
        {
          note,
          attempt,
          ticket: target.ticket,
          repo: target.repo,
        },
      );
      if (response.status === 409) {
        refreshRef.current();
      }
      return false;
    } catch (err: unknown) {
      if (!call.isCurrent() || call.controller.signal.aborted) {
        return false;
      }
      console.error("retryNotMade", err);
      if (options.resumed === true) {
        failures.current.set(id, NOT_SENT_WORDS);
        refreshRef.current();
        return false;
      }
      putEntry(
        id,
        { status: "failed", words: NOT_SENT_WORDS },
        {
          note,
          attempt,
          ticket: target.ticket,
          repo: target.repo,
        },
      );
      return false;
    } finally {
      call.finish();
    }
  };

  const sendRetry = useCallback((run: InboxRun, note: string) => startRetry(run, note), []);

  useEffect(() => {
    if (runs === undefined) {
      return;
    }
    const listed = new Map(runs.map((run) => [run.run, run]));
    for (const [id, entry] of Object.entries(entries.current)) {
      const listedRun = listed.get(id);
      const matches = listedRun !== undefined && (listedRun.attempt ?? 0) === entry.attempt;
      if (!matches) {
        if (entry.state.status === "sending" && active.current.has(id)) {
          continue;
        }
        drafts.current.delete(id);
        forget(id);
        continue;
      }
      scheduleExpiry(id);
      const words = failures.current.get(id);
      if (words !== undefined && entry.state.status === "sending") {
        putEntry(
          id,
          { status: "failed", words },
          {
            note: entry.note,
            attempt: entry.attempt,
            ticket: entry.ticket,
            repo: entry.repo,
          },
        );
        continue;
      }
      if (entry.state.status === "sending" && !active.current.has(id)) {
        // Resume only while the list still shows the run on the attempt the retry was sent from.
        void startRetry(
          {
            run: id,
            ticket: entry.ticket,
            repo: entry.repo,
            attempt: entry.attempt,
          },
          entry.note,
          { expiresAt: entry.expiresAt, resumed: true },
        );
      }
    }
  }, [runs]);

  return { retries, draftOf, setDraft, clearRetryFailure, sendRetry };
}
