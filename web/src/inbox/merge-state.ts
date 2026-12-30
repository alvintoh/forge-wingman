import { useCallback, useState } from "react";
import {
  type FateOf,
  JOINED_READ_MS,
  type Sent,
  answered,
  isServerFault,
  leaving,
  sendAction,
  unanswered,
  useActions,
  useResumed,
} from "./remembered";
import { type InboxRun, attemptKey } from "./run";

const MERGED_HOLD_MS = 3_000;
const MERGED_READ_DEADLINE_MS = 15_000;
const MERGED_REREAD_MS = 3_000;

// Why a merge the server refused with 409 cannot go ahead; a retry cannot change any of them.
const refusalWords: Record<string, string> = {
  cancelled: "This run was cancelled.",
  "no-pull-request": "This run has no pull request to merge.",
  "not-open": "The pull request is no longer open.",
  draft: "The pull request is still a draft.",
  "head-moved": "The pull request has new commits since this list was read.",
  "unconfirmed-decision": "The run's decision is not confirmed yet.",
  "checks-not-green": "The checks are not green.",
};

export function isRefusal(body: unknown): body is { reason: string; detail?: string } {
  return (
    typeof body === "object" &&
    body !== null &&
    "reason" in body &&
    typeof body.reason === "string" &&
    (!("detail" in body) || typeof body.detail === "string")
  );
}

// What a row shows once its MERGE PR is confirmed. sha is the head commit the owner confirmed; run is
// the row itself, which stays on screen until its merge has been shown.
export type RowState =
  | { status: "merging"; sha: string; run: InboxRun }
  | { status: "merged"; run: InboxRun }
  | { status: "failed"; words: string; sha: string; retry: boolean };

type Failure = { words: string; retry: boolean };

// checkAfter is how long after the answer a list read can tell whether the merge was made all the
// same; absent when the answer itself rules that out.
type Refusal = Failure & { checkAfter?: number };

const NOT_MADE: Failure = { words: "The merge was not made. Try again.", retry: true };

// failureOf words a merge that was refused. 409 is the server's refusal; the rest is the surface
// itself. retry says whether sending it again can change the answer. GitHub also refuses a merge
// already made, and the server refuses a run it cannot match to its pull request without asking GitHub.
async function failureOf(response: Response): Promise<Refusal> {
  if (response.status === 409) {
    const body: unknown = await response.json().catch(() => null);
    if (isRefusal(body) && body.reason === "github-refused") {
      const words = body.detail
        ? `GitHub refused the merge: ${body.detail}`
        : "GitHub refused the merge.";
      return { words, retry: true, checkAfter: 0 };
    }
    const words: string | undefined = isRefusal(body) ? refusalWords[body.reason] : undefined;
    if (words !== undefined) {
      const unmatched = isRefusal(body) && body.reason === "no-pull-request";
      return { words, retry: false, checkAfter: unmatched ? 0 : undefined };
    }
    return {
      words: isRefusal(body) ? `The merge was refused: ${body.reason}.` : "The merge was refused.",
      retry: false,
    };
  }
  if (response.status === 404) {
    return { words: "This run is no longer listed.", retry: false };
  }
  if (response.status === 503) {
    return { words: "Merging is not set up on this surface.", retry: false };
  }
  // The surface answers 500 only before it asks GitHub for the merge.
  if (response.status === 500) {
    return { ...NOT_MADE, checkAfter: 0 };
  }
  if (isServerFault(response)) {
    return {
      words: "GitHub could not be asked. Try again.",
      retry: true,
      checkAfter: JOINED_READ_MS,
    };
  }
  return NOT_MADE;
}

// wasMerged asks whether a run was merged, and once more if that fails; undefined when it cannot be
// told.
async function wasMerged(run: InboxRun): Promise<boolean | undefined> {
  const merged = await readMerged(run);
  if (merged !== undefined) {
    return merged;
  }
  await new Promise((resolve) => setTimeout(resolve, MERGED_REREAD_MS));
  return readMerged(run);
}

async function readMerged(run: InboxRun): Promise<boolean | undefined> {
  try {
    const response = await fetch(`/api/inbox?merged=${encodeURIComponent(run.run)}`, {
      cache: "no-store",
      signal: AbortSignal.timeout(MERGED_READ_DEADLINE_MS),
    });
    const body: unknown = await response.json();
    return typeof body === "object" &&
      body !== null &&
      "merged" in body &&
      typeof body.merged === "boolean"
      ? body.merged
      : undefined;
  } catch (err: unknown) {
    console.error("mergedNotRead", err);
    return undefined;
  }
}

// GitHub was read for the row, so it would not be listed had its pull request been merged.
function isRead(listed: InboxRun): boolean {
  return listed.head_sha !== undefined;
}

/** isMergeHeld is a merge that is out or made, so its row takes no action until it leaves. */
export function isMergeHeld(state: RowState | undefined): boolean {
  return state !== undefined && state.status !== "failed";
}

/**
 * withHeldRuns is the runs as last read, with each merge out or made whose run the read already left
 * out back in its place, newest first, so its row says Merged before it leaves.
 */
export function withHeldRuns(read: InboxRun[], rows: Record<string, RowState>): InboxRun[] {
  const runs = [...read];
  for (const state of Object.values(rows)) {
    if (state.status === "failed" || runs.some((run) => run.run === state.run.run)) {
      continue;
    }
    const updatedAt = Date.parse(state.run.updated_at);
    const older = runs.findIndex((run) => Date.parse(run.updated_at) < updatedAt);
    runs.splice(older < 0 ? runs.length : older, 0, state.run);
  }
  return runs;
}

export type Merges = {
  // Each row's merge state, keyed by attemptKey, so a response only ever writes its own row.
  rows: Record<string, RowState>;
  // The words the live region tells, so a row that leaves with its merge still announces it.
  announcement: string;
  // Tells the live region something; the retries share it.
  announce: (words: string) => void;
  merge: (run: InboxRun, sha: string) => Promise<void>;
  clearRefusal: (run: InboxRun) => void;
};

type MergeActions = Merges & {
  // Shows a run another action found merged, then lets its row leave.
  showMerged: (run: InboxRun) => void;
};

// useMerges holds the merges made from the list beside the read itself, so a merge in flight and
// the re-read after it outlive the Overview being closed and opened again, and a reload.
export function useMerges(fateOf: FateOf, refresh: () => void): MergeActions {
  const { states: rows, begin, show, end } = useActions<RowState>("merge");
  const [announcement, setAnnouncement] = useState("");

  // Opening a row's confirm clears the words of a refusal a retry could not change.
  const clearRefusal = useCallback(
    (run: InboxRun) => {
      const shown = rows[attemptKey(run)];
      if (shown?.status === "failed" && !shown.retry) {
        end(run);
      }
    },
    [rows, end],
  );

  // The merged row leaves with the re-read; the list moves the focus it held.
  const holdMerged = useCallback(
    async (run: InboxRun, at: number) => {
      show(run, { status: "merged", run });
      await new Promise((resolve) => setTimeout(resolve, MERGED_HOLD_MS));
      await fateOf(run, leaving(at));
      end(run);
    },
    [show, fateOf, end],
  );

  const showMerged = useCallback(
    (run: InboxRun) => {
      const at = Date.now();
      if (begin(run, { status: "merged", run }, at)) {
        void holdMerged(run, at);
      }
    },
    [begin, holdMerged],
  );

  const finishMerged = useCallback(
    (run: InboxRun, at: number) => {
      setAnnouncement(`Merged ${run.ticket} in ${run.repo}.`);
      return holdMerged(run, at);
    },
    [holdMerged],
  );

  const fail = useCallback(
    (run: InboxRun, sha: string, { words, retry }: Failure) => {
      end(run, { status: "failed", words, retry, sha });
      setAnnouncement(`${run.ticket} in ${run.repo} was not merged. ${words}`);
    },
    [end],
  );

  // finish settles a merge that may have been made though no answer says so. GitHub is asked even when
  // the run is still listed, since that read can have begun before the merge.
  const finish = useCallback(
    async (run: InboxRun, sha: string, sent: Sent, failure: Failure) => {
      const fate = await fateOf(run, sent, isRead);
      const merged = fate === "unknown" ? undefined : await wasMerged(run);
      if (merged === true) {
        await finishMerged(run, sent.at);
        return;
      }
      if (fate === "listed") {
        fail(run, sha, failure);
        return;
      }
      end(run);
      const where = `${run.ticket} in ${run.repo}`;
      setAnnouncement(
        merged === false
          ? `${where} was not merged.`
          : `Whether ${where} was merged could not be read.`,
      );
    },
    [fateOf, finishMerged, fail, end],
  );

  // merge posts the head commit the owner confirmed; the server merges only if it is still the PR's
  // head.
  const merge = useCallback(
    async (listed: InboxRun, sha: string) => {
      const run = { ...listed, head_sha: sha };
      const at = Date.now();
      if (!begin(run, { status: "merging", sha, run }, at)) {
        return;
      }
      setAnnouncement(`Merging ${run.ticket} in ${run.repo}.`);
      const response = await sendAction(run, "merge", { expected_head_sha: sha });
      if (response?.ok) {
        await finishMerged(run, at);
        return;
      }
      if (response === null) {
        await finish(run, sha, unanswered(at), NOT_MADE);
        return;
      }
      const refusal = await failureOf(response);
      if (refusal.checkAfter !== undefined) {
        await finish(run, sha, answered(at, refusal.checkAfter), refusal);
        return;
      }
      fail(run, sha, refusal);
      refresh();
    },
    [begin, finishMerged, finish, fail, refresh],
  );

  const resume = useCallback(
    (run: InboxRun, at: number) => {
      const sha = run.head_sha ?? "";
      if (begin(run, { status: "merging", sha, run }, at)) {
        void finish(run, sha, unanswered(at), NOT_MADE);
      }
    },
    [begin, finish],
  );
  useResumed("merge", resume);

  return { rows, announcement, announce: setAnnouncement, merge, clearRefusal, showMerged };
}
