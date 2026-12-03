import type { ReactNode } from "react";
import {
  describeRunSuccess,
  isRunSuccess,
  RUN_SUCCESS_DEFINITION,
  type RunSuccess,
} from "./run-success";
import { RunHistory } from "./run-history";
import { TargetCard } from "./target-card";
import { useRead, type Read } from "./use-read";

const HELD_VIEW = describeRunSuccess({
  recent: { passed: 24, runs: 30, rate: 24 / 30 },
  previous: { passed: 27, runs: 30, rate: 27 / 30 },
  failure: { class: "agent-timeout", count: 4 },
});

/**
 * RunSuccessCard is the Statistics card for run success: the last 30 counted runs as a shape, a word
 * and a figure against the target, the 30 runs before them and the most common stop, then the last
 * settled runs as its closing section. The endpoint is pooled, so a project chosen on the page leaves
 * the figures as All draws them, while the runs section follows the project.
 */
export function RunSuccessCard({ project }: { project: string | null }) {
  const read = useRead("/api/run-success", isRunSuccess, "runSuccessNotRead");
  return (
    <RunSuccessCardView read={read}>
      <RunHistory project={project} />
    </RunSuccessCardView>
  );
}

// RunSuccessCardView draws the card for the read it is given, with the children as its last section:
// they read for themselves, so the card's state never decides theirs.
export function RunSuccessCardView({
  read,
  children,
}: {
  read: Read<RunSuccess>;
  children: ReactNode;
}) {
  return (
    <TargetCard
      id="run-success-title"
      caption="run success"
      definition={RUN_SUCCESS_DEFINITION}
      read={read}
      describe={describeRunSuccess}
      held={HELD_VIEW}
      reading="Reading the run success…"
      failed="The run success could not be read."
    >
      {children}
    </TargetCard>
  );
}
