import { Link } from "@tanstack/react-router";
import { captionClass } from "../caption";
import { StatusMark } from "../status-mark";
import { projectRateLine, rateLine, widestProjectLine } from "./format";
import type { MergeState, Tile } from "./types";

const ON_WORD = "Auto-merge is on";
const OFF_WORD = "Auto-merge is off";

// Status is auto-merge's effectiveness as a shape and a word: the owner's switch
// and the escape latch enter it, and the rate, a guideline, does not.
function Status({ merge }: { merge: MergeState }) {
  const on = merge.effective;
  return (
    <>
      <StatusMark kind={on ? "on" : "off"} />
      <p
        role="status"
        className={`text-title leading-6 font-semibold ${on ? "text-ok" : "text-ink"}`}
      >
        {on ? ON_WORD : OFF_WORD}
      </p>
    </>
  );
}

// Rules says who merges what: the switch is the only thing that stops auto-merge.
function Rules() {
  return (
    <ul className="mt-3 list-disc space-y-1.5 pl-3.5 text-label leading-4.5 text-ink2 marker:text-ink">
      <li>Merges itself: any size, including open review findings.</li>
      <li>You merge: front-end changes.</li>
    </ul>
  );
}

// The outlined pill that links to the settings: 36x22 to the eye, 44x44 to the finger.
function SettingsPill() {
  return (
    <Link
      to="/config"
      aria-label="Auto-merge settings"
      className="group inline-flex min-h-11 min-w-11 shrink-0 items-center justify-center focus-visible:outline-none!"
    >
      <span className="inline-flex h-5.5 w-9 items-center justify-center rounded-full border border-ink2 bg-card text-ink2 group-focus-visible:outline-3 group-focus-visible:outline-offset-2 group-focus-visible:outline-accent">
        <svg aria-hidden="true" width="17" height="4" viewBox="0 0 21 5" fill="currentColor">
          <circle cx="2.5" cy="2.5" r="2.5" />
          <circle cx="10.5" cy="2.5" r="2.5" />
          <circle cx="18.5" cy="2.5" r="2.5" />
        </svg>
      </span>
    </Link>
  );
}

export type MergeStatusCardProps = {
  merge: MergeState;
  // A chosen project's name and trailing-30 tile, whose rate replaces the pooled one in the line.
  project?: { name: string; tile: Tile };
};

/**
 * MergeStatusCard is the Autonomy page's auto-merge card: the caption and the settings pill, the
 * state as a shape and a word, the rate against the 20% guideline it is measured by, and who merges
 * what. The page draws it once the state has been read; the wait and the failure are page text, not
 * this card.
 */
export function MergeStatusCard({ merge, project }: MergeStatusCardProps) {
  return (
    <section aria-labelledby="auto-merge-card" className="card-frame py-4 max-sm:-mx-2.5">
      <h2 id="auto-merge-card" className={`${captionClass} text-ink2`}>
        auto-merge
      </h2>
      <div className="mt-1 flex min-h-11 items-center justify-between gap-3">
        <div className="flex items-center gap-2">
          <Status merge={merge} />
        </div>
        <SettingsPill />
      </div>
      {/* Both lines the card can draw sit invisible in the same cell, so it is as tall in every state. */}
      <p className="mt-1 grid grid-cols-1 text-body leading-5.5 text-ink2">
        <span className="col-start-1 row-start-1 min-w-0 wrap-anywhere">
          {project === undefined ? rateLine(merge) : projectRateLine(project.name, project.tile)}
        </span>
        <span
          aria-hidden="true"
          className="invisible col-start-1 row-start-1 min-w-0 wrap-anywhere"
        >
          {rateLine(merge)}
        </span>
        <span
          aria-hidden="true"
          className="invisible col-start-1 row-start-1 min-w-0 wrap-anywhere"
        >
          {widestProjectLine(merge, project?.tile.asked ?? 0)}
        </span>
      </p>
      <Rules />
    </section>
  );
}
