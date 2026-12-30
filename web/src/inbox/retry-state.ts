import { useCallback, useRef } from "react";
import { isRefusal } from "./merge-state";
import {
  type FateOf,
  answered,
  isServerFault,
  leaving,
  sendAction,
  unanswered,
  useActions,
  useResumed,
} from "./remembered";
import { type InboxRun, attemptKey } from "./run";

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

export type Retries = {
  // Each row's retry in flight or refused, keyed by attemptKey, so a response only ever writes its
  // own row.
  retries: Record<string, RetryState>;
  // The note typed for a run and not sent. It lives in the provider, so closing the dialog or the
  // Overview keeps it and a reload drops it; nothing is stored.
  draftOf: (run: string) => string;
  setDraft: (run: string, note: string) => void;
  // Opening a row's dialog clears the words of an earlier refusal.
  clearRetryFailure: (run: InboxRun) => void;
  // sendRetry resolves true when the server queued the run again, or its attempt left the list.
  sendRetry: (run: InboxRun, note: string) => Promise<boolean>;
};

// useRetries holds the retries made from the list beside the read itself, and the notes typed for
// them. announce is the live region merges use as well.
export function useRetries(
  fateOf: FateOf,
  refresh: () => void,
  announce: (words: string) => void,
): Retries {
  const { states: retries, begin, end } = useActions<RetryState>("retry");
  const drafts = useRef(new Map<string, string>());

  const draftOf = useCallback((run: string) => drafts.current.get(run) ?? "", []);
  const setDraft = useCallback((run: string, note: string) => {
    drafts.current.set(run, note);
  }, []);

  const clearRetryFailure = useCallback(
    (run: InboxRun) => {
      if (retries[attemptKey(run)]?.status === "failed") {
        end(run);
      }
    },
    [retries, end],
  );

  // sendRetry posts the note and the attempt the owner saw; the server queues the run only if it is
  // still on it. A refusal means the list is stale, so it is read again; with no answer, or a
  // server that failed, the retry counts as not sent only if its attempt is still listed.
  const sendRetry = useCallback(
    async (run: InboxRun, note: string) => {
      const at = Date.now();
      if (!begin(run, { status: "sending" }, at)) {
        return false;
      }
      const response = await sendAction(run, "retry", {
        note,
        expected_attempt: run.attempt ?? 0,
      });
      if (response?.ok) {
        drafts.current.delete(run.run);
        announce(`Retry queued for ${run.ticket} in ${run.repo}.`);
        void fateOf(run, leaving(at)).then(() => end(run));
        return true;
      }
      if (response !== null && !isServerFault(response)) {
        end(run, { status: "failed", words: await failureOf(response) });
        if (response.status === 409) {
          refresh();
        }
        return false;
      }
      const sent = response === null ? unanswered(at) : answered(at);
      if ((await fateOf(run, sent)) === "left") {
        end(run);
        return true;
      }
      end(run, { status: "failed", words: NOT_SENT_WORDS });
      return false;
    },
    [begin, end, announce, fateOf, refresh],
  );

  // The note went with the page, so a retry that turns out not to be made leaves its row as listed.
  const resume = useCallback(
    (run: InboxRun, at: number) => {
      if (begin(run, { status: "sending" }, at)) {
        void fateOf(run, unanswered(at)).then(() => end(run));
      }
    },
    [begin, fateOf, end],
  );
  useResumed("retry", resume);

  return { retries, draftOf, setDraft, clearRetryFailure, sendRetry };
}
