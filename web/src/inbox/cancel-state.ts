import { useCallback } from "react";
import {
  type FateOf,
  type Sent,
  answered,
  leaving,
  sendAction,
  unanswered,
  useActions,
  useResumed,
} from "./remembered";
import { type InboxRun, isInboxRun } from "./run";

/** What a row shows while its cancel is under way, once it is made, or why it did not go through. */
export type CancelState =
  | { status: "sending" }
  | { status: "cancelled" }
  | { status: "failed"; words: string };

// What the surface answered a cancel with; unanswered is none that says
// whether it was made.
type CancelOutcome =
  | { status: "cancelled" }
  | { status: "already-cancelled" }
  | { status: "already-merged" }
  | { status: "failed"; words: string }
  | { status: "unanswered"; sent: Sent };

const NOT_RECORDED_WORDS = "The surface could not record it. Try again.";

function isAnswer(body: unknown): body is { status: string } {
  if (typeof body !== "object" || body === null) {
    return false;
  }
  return "status" in body && typeof body.status === "string";
}

// failureOf words a cancel that did not go through: 401 a request that lost its sign-in, 404 a run
// no longer listed, 409 one that neither waits on the owner nor has stopped for it, 503 a surface
// with no run store, another 5xx a write it could not make, and the rest the surface refusing it. A
// cancel sent again after one that was written all the same is answered as already made.
function failureOf(response: Response): string {
  if (response.status === 401) {
    return "You are not signed in.";
  }
  if (response.status === 404) {
    return "The run is no longer listed.";
  }
  if (response.status === 409) {
    return "The run is no longer waiting on you.";
  }
  if (response.status === 503) {
    return "Removing is not set up on this surface.";
  }
  if (response.status >= 500) {
    return NOT_RECORDED_WORDS;
  }
  return "The surface refused it. Try again.";
}

// sendCancel asks the surface to cancel run, as the owner it is signed in as. A run already cancelled
// or merged is answered as such rather than cancelled twice.
async function sendCancel(run: InboxRun, at: number): Promise<CancelOutcome> {
  const response = await sendAction(run, "cancel", {});
  if (response === null) {
    return { status: "unanswered", sent: unanswered(at) };
  }
  if (!response.ok) {
    return { status: "failed", words: failureOf(response) };
  }
  const body: unknown = await response.json().catch(() => null);
  const status = isAnswer(body) ? body.status : "";
  // Only what the endpoint documents counts. An answer nothing here knows is none, so a row never
  // reports a cancel that may not have happened.
  switch (status) {
    case "cancelled":
      return { status: "cancelled" };
    case "already-cancelled":
      return { status: "already-cancelled" };
    case "already-merged":
      return { status: "already-merged" };
    default:
      return { status: "unanswered", sent: answered(at) };
  }
}

/** isCancelHeld is a cancel that is out or made, so its row takes no action until it leaves. */
export function isCancelHeld(state: CancelState | undefined): boolean {
  return state?.status === "sending" || state?.status === "cancelled";
}

export type Cancels = {
  // Each row's cancel in flight, made or refused, keyed by attemptKey, so a response only ever writes
  // its own row.
  cancels: Record<string, CancelState>;
  cancel: (run: InboxRun) => Promise<void>;
};

// useCancels holds the cancels made from the list beside the read itself, so a cancel in flight, a
// cancel made and the words of one that failed outlive the Overview being closed and opened again,
// and one in flight a reload. announce is the live region merges and retries use as well; showMerged
// shows a run found merged as a merge does.
export function useCancels(
  fateOf: FateOf,
  refresh: () => void,
  announce: (words: string) => void,
  showMerged: (run: InboxRun) => void,
): Cancels {
  const { states: cancels, begin, show, end } = useActions<CancelState>("cancel");

  const fail = useCallback(
    (run: InboxRun, words: string) => {
      end(run, { status: "failed", words });
      announce(`${run.ticket} in ${run.repo} was not removed. ${words}`);
    },
    [end, announce],
  );

  // finish settles a cancel no answer spoke for: it failed if its run is still listed.
  const finish = useCallback(
    async (run: InboxRun, sent: Sent) => {
      if ((await fateOf(run, sent)) === "listed") {
        fail(run, NOT_RECORDED_WORDS);
        return;
      }
      end(run);
    },
    [fateOf, fail, end],
  );

  // cancel posts one cancel. The row says it is under way and then says it is cancelled until a
  // re-read removes it, or says why it did not go through.
  const cancel = useCallback(
    async (run: InboxRun) => {
      const at = Date.now();
      if (!begin(run, { status: "sending" }, at)) {
        return;
      }
      const where = `${run.ticket} in ${run.repo}`;
      const outcome = await sendCancel(run, at);
      switch (outcome.status) {
        case "unanswered":
          await finish(run, outcome.sent);
          return;
        case "failed":
          fail(run, outcome.words);
          refresh();
          return;
        case "already-merged":
          announce(`${where} was already merged.`);
          end(run);
          showMerged(run);
          return;
        case "already-cancelled":
          announce(`${where} was already removed.`);
          break;
        case "cancelled":
          announce(`Removed ${where}.`);
          break;
      }
      show(run, { status: "cancelled" });
      await fateOf(run, leaving(at));
      end(run);
    },
    [begin, show, end, fail, finish, fateOf, refresh, announce, showMerged],
  );

  const resume = useCallback(
    (run: InboxRun, at: number) => {
      if (begin(run, { status: "sending" }, at)) {
        void finish(run, unanswered(at));
      }
    },
    [begin, finish],
  );
  useResumed("cancel", isInboxRun, resume);

  return { cancels, cancel };
}
