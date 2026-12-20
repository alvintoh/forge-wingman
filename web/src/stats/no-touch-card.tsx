import { useCallback } from "react";
import { describeNoTouch, isNoTouch, NO_TOUCH_DEFINITION, type NoTouch } from "./no-touch";
import { readFor, scopedUrl } from "./scoped-url";
import { TargetCard } from "./target-card";
import { useRead, type Read } from "./use-read";

const HELD_VIEW = describeNoTouch({
  recent: { passed: 26, prs: 30, rate: 26 / 30 },
  baseline: { passed: 84, prs: 100, rate: 0.84 },
});

/**
 * NoTouchCard is the Statistics card for no-touch merges: the last 30 counted back-end PRs as a word
 * and a figure against the target, and the last 100. A project chosen on the page narrows them to its
 * own back-end PRs; name is how the page names it.
 */
export function NoTouchCard({ project, name }: { project: string | null; name: string | null }) {
  const url = scopedUrl("/api/no-touch", project);
  const read = useRead(url, isNoTouch, "noTouchNotRead");
  return <NoTouchCardView read={readFor(read, url)} name={name} />;
}

/** NoTouchCardView draws the card for the read it is given, naming the chosen project where it must. */
export function NoTouchCardView({
  read,
  name = null,
}: {
  read: Read<NoTouch>;
  name?: string | null;
}) {
  const describe = useCallback((body: NoTouch) => describeNoTouch(body, name), [name]);
  return (
    <TargetCard
      id="no-touch-title"
      caption="no-touch merges"
      definition={NO_TOUCH_DEFINITION}
      read={read}
      describe={describe}
      holdHeight={name !== null}
      held={HELD_VIEW}
      reading="Reading the no-touch merges…"
      failed="The no-touch merges could not be read."
    />
  );
}
