import { Link } from "@tanstack/react-router";
import { captionClass } from "../caption";
import { displayName } from "../project-list";
import type { Project } from "../project-list";
import { StatusMark } from "../status-mark";
import type { ChosenProject } from "./chosen-project";
import { projectRateLine, rateLine, widestProjectLine } from "./format";
import type { MergeState } from "./types";

const ON_WORD = "Auto-merge is on";
const OFF_WORD = "Auto-merge is off";

// Status is auto-merge's effectiveness as a shape and a word.
function Status({ on }: { on: boolean }) {
  return (
    <>
      <StatusMark kind={on ? "on" : "off"} />
      <div className="grid text-title leading-6 font-semibold">
        <p role="status" className={`col-start-1 row-start-1 ${on ? "text-ok" : "text-ink"}`}>
          {on ? ON_WORD : OFF_WORD}
        </p>
        {/* The wider word sits invisible in the same cell, so both states wrap alike. */}
        <span aria-hidden="true" className="invisible col-start-1 row-start-1">
          {OFF_WORD}
        </span>
      </div>
    </>
  );
}

// The most projects the front-end line names before it counts the rest.
const NAMED = 2;

// frontEndLine says whose front-end changes wait for the owner, or null when none do. What the
// server could not read waits, and is said without naming a project.
function frontEndLine({ merge, project, projects }: MergeStatusCardProps): string | null {
  const off = merge.front_end_off;
  const unnamed = "You merge: front-end changes.";
  if (off === null) {
    return unnamed;
  }
  if (project !== undefined) {
    return off.includes(project.repository) ? unnamed : null;
  }
  if (off.length === 0) {
    return null;
  }
  const names = off.slice(0, NAMED).map((name) => displayName(name, projects));
  const list =
    off.length > NAMED ? `${names.join(", ")} and ${off.length - NAMED} more` : names.join(" and ");
  return `You merge: front-end changes in ${list}.`;
}

// Rules says who merges what while auto-merge is on.
function Rules(props: MergeStatusCardProps) {
  const line = frontEndLine(props);
  return (
    <ul className="mt-3 list-disc space-y-1.5 pl-3.5 text-label leading-4.5 text-ink2 marker:text-ink">
      <li>Merges itself: any size, including open review findings.</li>
      {line !== null && <li className="wrap-anywhere">{line}</li>}
    </ul>
  );
}

// The outlined pill that links to the settings, the chosen project's own open: 36x22 to the eye,
// 44x44 to the finger.
function SettingsPill({ project }: Pick<MergeStatusCardProps, "project">) {
  return (
    <Link
      to="/config"
      search={project === undefined ? {} : { project: project.repository }}
      aria-label={`Auto-merge settings${project === undefined ? "" : ` for ${project.name}`}`}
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
  // The chosen project, whose own state and rate the card shows in place of the pooled ones.
  project?: ChosenProject & { name: string; repository: string };
  // Every listed project, which the card names one among.
  projects: readonly Project[];
};

const CAPTION = `${captionClass} text-ink2`;

// Caption names the card's scope on one line: only a project's name is cut, never its brackets.
function Caption({ id, name }: { id: string; name: string | undefined }) {
  if (name === undefined) {
    return (
      <h2 id={id} className={CAPTION}>
        auto-merge (all projects)
      </h2>
    );
  }
  return (
    <h2 id={id} aria-label={`auto-merge (${name})`} className={`${CAPTION} flex whitespace-nowrap`}>
      <span>auto-merge (</span>
      <span title={name} className="min-w-0 truncate">
        {name}
      </span>
      <span>)</span>
    </h2>
  );
}

/**
 * MergeStatusCard is the Autonomy page's auto-merge card: the caption and the settings pill, the
 * state as a shape and a word, the rate, and who merges what, for all projects or the chosen one.
 * The page draws it once the state has been read; the wait and the failure are page text, not this
 * card.
 */
export function MergeStatusCard({ merge, project, projects }: MergeStatusCardProps) {
  return (
    <section aria-labelledby="auto-merge-card" className="card-frame py-4 max-sm:-mx-2.5">
      <Caption id="auto-merge-card" name={project?.name} />
      <div className="mt-1 flex min-h-11 items-center justify-between gap-3">
        <div className="flex items-center gap-2">
          <Status on={(project ?? merge).effective} />
        </div>
        <SettingsPill project={project} />
      </div>
      {/* The longest lines sit invisible in the same cell, so no choice of project changes the height. */}
      <p className="mt-1 grid grid-cols-1 text-body leading-5.5 text-ink2">
        <span className="col-start-1 row-start-1 min-w-0 wrap-anywhere">
          {project === undefined ? rateLine(merge) : projectRateLine(merge, project, project.tile)}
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
          {widestProjectLine(merge)}
        </span>
      </p>
      <Rules merge={merge} project={project} projects={projects} />
    </section>
  );
}
