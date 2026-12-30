import { useCallback } from "react";
import {
  type Attempt,
  type FateOf,
  answered,
  isAttempt,
  sendAction,
  unanswered,
  useActions,
  useResumed,
} from "../inbox/remembered";
import { attemptKey } from "../inbox/run";
import type { RemovalStanding, RunningRun } from "./run";

export type Removals = {
  // standingOf is what run's row says of its removal, undefined with none asked for.
  standingOf: (run: RunningRun) => RemovalStanding | undefined;
  remove: (run: Attempt) => Promise<void>;
};

/**
 * useRemovals asks the surface to remove a run, once per press. The surface keeps the request, so the
 * list says how it stands; what is held here is only the time until the list knows of it, and it
 * outlives a reload.
 */
export function useRemovals(fateOf: FateOf<RunningRun>, refresh: () => void): Removals {
  const { states, begin, end } = useActions<RemovalStanding>("remove");

  // finish settles a request no answer spoke for: it was made if the run left the list, or the list
  // has it as being removed.
  const finish = useCallback(
    async (run: Attempt, at: number) => {
      let recorded = false;
      const fate = await fateOf(run, unanswered(at), (listed) => {
        recorded = listed.removal === "removing";
        return true;
      });
      end(run, fate === "left" || recorded ? undefined : "failed");
    },
    [fateOf, end],
  );

  const remove = useCallback(
    async (run: Attempt) => {
      const at = Date.now();
      if (!begin(run, "removing", at)) {
        return;
      }
      const response = await sendAction(run, "remove", { attempt: run.attempt });
      if (response === null) {
        await finish(run, at);
        return;
      }
      // 404 and 409 are a run no longer running, or on a later attempt: the list then says so itself.
      if (response.ok || response.status === 404 || response.status === 409) {
        await fateOf(run, answered(at));
        end(run);
        return;
      }
      end(run, "failed");
      refresh();
    },
    [begin, end, finish, fateOf, refresh],
  );

  const resume = useCallback(
    (run: Attempt, at: number) => {
      if (begin(run, "removing", at)) {
        void finish(run, at);
      }
    },
    [begin, finish],
  );
  useResumed("remove", isAttempt, resume);

  const standingOf = useCallback(
    (run: RunningRun) => {
      const here = states[attemptKey(run)];
      if (here === "removing") {
        return here;
      }
      return run.removal === "removing" || run.removal === "failed" ? run.removal : here;
    },
    [states],
  );

  return { standingOf, remove };
}
