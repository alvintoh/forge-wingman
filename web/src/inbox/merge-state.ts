import { useCallback, useState } from "react";
import {
  type FateOf,
  answered,
  leaving,
  sendAction,
  unanswered,
  useActions,
  useResumed,
} from "./remembered";
import { type InboxRun, attemptKey } from "./run";

const MERGED_HOLD_MS = 3_000;
const MERGED_READ_DEADLINE_MS = 15_000;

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

const NOT_MADE: Failure = { words: "The merge was not made. Try again.", retry: true };

// failureOf words a merge that was refused. 409 is the server's refusal; the rest is the surface
// itself. retry says whether sending it again can change the answer.
async function failureOf(response: Response): Promise<Failure> {
  if (response.status === 409) {
    const body: unknown = await response.json().catch(() => null);
    if (isRefusal(body) && body.reason === "github-refused") {
      const words = body.detail
        ? `GitHub refused the merge: ${body.detail}`
        : "GitHub refused the merge.";
      return { words, retry: true };
    }
    const words: string | undefined = isRefusal(body) ? refusalWords[body.reason] : undefined;
    if (words !== undefined) {
      return { words, retry: false };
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
  return NOT_MADE;
}

// wasMerged asks whether a run the list no longer shows was merged; undefined when it cannot be told.
async function wasMerged(run: InboxRun): Promise<boolean | undefined> {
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
export function useMerges(fateOf: FateOf): MergeActions {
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

  // finish settles a merge that no answer said was made. A refusal can follow a merge made all the
  // same, so the row says it failed only once the list has been read after it.
  const finish = useCallback(
    async (run: InboxRun, sha: string, at: number, refusal: Failure | null) => {
      const sent = refusal === null ? unanswered(at) : answered(at);
      const fate = await fateOf(run, sent, isRead);
      const merged = fate === "left" ? await wasMerged(run) : false;
      if (merged === true) {
        await finishMerged(run, at);
        return;
      }
      const failure = refusal ?? (fate === "listed" ? NOT_MADE : null);
      if (failure === null || merged === undefined) {
        end(run);
        return;
      }
      end(run, fate === "left" ? undefined : { status: "failed", ...failure, sha });
      setAnnouncement(`${run.ticket} in ${run.repo} was not merged. ${failure.words}`);
    },
    [fateOf, finishMerged, end],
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
      await finish(run, sha, at, response === null ? null : await failureOf(response));
    },
    [begin, finishMerged, finish],
  );

  const resume = useCallback(
    (run: InboxRun, at: number) => {
      const sha = run.head_sha ?? "";
      if (begin(run, { status: "merging", sha, run }, at)) {
        void finish(run, sha, at, null);
      }
    },
    [begin, finish],
  );
  useResumed("merge", resume);

  return { rows, announcement, announce: setAnnouncement, merge, clearRefusal, showMerged };
}
