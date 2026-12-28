import { Link } from "@tanstack/react-router";
import { captionClass } from "../caption";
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

// frontEndLine is the card's "You merge" line for front-end changes, or null
// when every project merges them itself.
function frontEndLine(merge: MergeState, project: MergeCardProject | undefined): string | null {
  const off = merge.front_end_off ?? [];
  if (project !== undefined) {
    const repository = project.repository.toLowerCase();
    const waits =
      merge.reason === "switch-unread" || off.some((entry) => entry.toLowerCase() === repository);
    return waits ? "You merge: front-end changes." : null;
  }
  if (off.length === 0) {
    return merge.reason === "switch-unread" ? "You merge: front-end changes." : null;
  }
  const counts = new Map<string, number>();
  for (const repository of off) {
    const name = repository.slice(repository.lastIndexOf("/") + 1);
    counts.set(name, (counts.get(name) ?? 0) + 1);
  }
  const names = off.map((repository) => {
    const name = repository.slice(repository.lastIndexOf("/") + 1);
    return (counts.get(name) ?? 0) > 1 ? repository : name;
  });
  const listed = names.slice(0, 2);
  if (names.length > 2) {
    listed.push(`${names.length - 2} more`);
  }
  const last = listed.pop();
  let joined = "";
  if (last !== undefined) {
    joined = listed.length === 0 ? last : `${listed.join(", ")} and ${last}`;
  }
  return `You merge: front-end changes in ${joined}.`;
}

// Rules says who merges what while auto-merge is on.
function Rules({ merge, project }: { merge: MergeState; project: MergeCardProject | undefined }) {
  const line = frontEndLine(merge, project);
  return (
    <ul className="mt-3 list-disc space-y-1.5 pl-3.5 text-label leading-4.5 text-ink2 marker:text-ink">
      <li>Merges itself: any size, including open review findings.</li>
      {line !== null && <li>{line}</li>}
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
};

type MergeCardProject = NonNullable<MergeStatusCardProps["project"]>;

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
export function MergeStatusCard({ merge, project }: MergeStatusCardProps) {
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
      <Rules merge={merge} project={project} />
    </section>
  );
}
