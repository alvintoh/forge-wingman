import { useCallback, type ReactNode } from "react";
import {
  describeRunSuccess,
  isRunSuccess,
  RUN_SUCCESS_DEFINITION,
  type RunSuccess,
} from "./run-success";
import { RunHistory } from "./run-history";
import { readFor, scopedUrl } from "./scoped-url";
import { TargetCard } from "./target-card";
import { useRead, type Read } from "./use-read";

const HELD_VIEW = describeRunSuccess({
  recent: { passed: 24, runs: 30, rate: 24 / 30 },
  baseline: { passed: 88, runs: 100, rate: 0.88 },
  failure: { class: "agent-timeout", count: 4 },
});

type Scope = {
  // The chosen repository, or null for every project.
  project: string | null;
  // The chosen project as the page names it, or null for every project.
  name: string | null;
};

/**
 * RunSuccessCard is the Statistics card for run success: the last 30 counted runs as a shape, a word
 * and a figure against the target, the last 100 and the most common stop, then the last
 * settled runs as its closing section. A project chosen on the page narrows the figures and the runs
 * to its own.
 */
export function RunSuccessCard({ project, name }: Scope) {
  const url = scopedUrl("/api/run-success", project);
  const read = useRead(url, isRunSuccess, "runSuccessNotRead");
  return (
    <RunSuccessCardView read={readFor(read, url)} name={name}>
      <RunHistory project={project} name={name} />
    </RunSuccessCardView>
  );
}

// RunSuccessCardView draws the card for the read it is given, with the children as its last section:
// they read for themselves, so the card's state never decides theirs.
export function RunSuccessCardView({
  read,
  name = null,
  children,
}: {
  read: Read<RunSuccess>;
  name?: string | null;
  children: ReactNode;
}) {
  const describe = useCallback((body: RunSuccess) => describeRunSuccess(body, name), [name]);
  return (
    <TargetCard
      id="run-success-title"
      caption="run success"
      definition={RUN_SUCCESS_DEFINITION}
      read={read}
      describe={describe}
      holdHeight={name !== null}
      held={HELD_VIEW}
      reading="Reading the run success…"
      failed="The run success could not be read."
    >
      {children}
    </TargetCard>
  );
}
