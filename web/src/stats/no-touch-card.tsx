import { describeNoTouch, isNoTouch, NO_TOUCH_DEFINITION, type NoTouch } from "./no-touch";
import { TargetCard } from "./target-card";
import { useRead, type Read } from "./use-read";

const HELD_VIEW = describeNoTouch({
  recent: { passed: 26, prs: 30, rate: 26 / 30 },
  previous: { passed: 25, prs: 30, rate: 25 / 30 },
});

/**
 * NoTouchCard is the Statistics card for no-touch merges: the last 30 counted back-end PRs as a word
 * and a figure against the target, and the 30 before them. The endpoint is pooled, so a project
 * chosen on the page leaves the figures as All draws them.
 */
export function NoTouchCard() {
  const read = useRead("/api/no-touch", isNoTouch, "noTouchNotRead");
  return <NoTouchCardView read={read} />;
}

/** NoTouchCardView draws the card for the read it is given. */
export function NoTouchCardView({ read }: { read: Read<NoTouch> }) {
  return (
    <TargetCard
      id="no-touch-title"
      caption="no-touch merges"
      definition={NO_TOUCH_DEFINITION}
      read={read}
      describe={describeNoTouch}
      held={HELD_VIEW}
      reading="Reading the no-touch merges…"
      failed="The no-touch merges could not be read."
    />
  );
}
