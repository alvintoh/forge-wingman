import type { Project } from "../project-list";
import { PROJECT_FIELDS, isSavedSwitches, switchesOf } from "./project-switches";
import type { ProjectField, ProjectSwitches, SavedSwitches } from "./project-switches";
import { post } from "./save-state";

// The settings endpoint sets no deadline of its own, so a save still open at 15 seconds has stalled:
// it ends as not saved, and the list read again says whether it was made after all.
const SAVE_DEADLINE_MS = 15_000;

/** The value each switch was set to in the window, for those the owner pressed. */
export type Chosen = Partial<Record<ProjectField, boolean>>;

/** Where a window's save is: not sent or answered, under way, or refused. */
export type SettingsStatus = "idle" | "saving" | "failed";

/** shownSwitches is project with what was chosen in place of what is saved. */
export function shownSwitches(project: ProjectSwitches, chosen: Chosen): ProjectSwitches {
  return { ...project, ...chosen };
}

/** withFlipped is chosen with the opposite of what field's switch shows. */
export function withFlipped(project: ProjectSwitches, chosen: Chosen, field: ProjectField): Chosen {
  return { ...chosen, [field]: !shownSwitches(project, chosen)[field] };
}

/** changesOf is what a save sends: the chosen values that differ from the saved ones. */
export function changesOf(project: ProjectSwitches, chosen: Chosen): Chosen {
  const changes: Chosen = {};
  for (const field of PROJECT_FIELDS) {
    if (chosen[field] !== undefined && chosen[field] !== project[field]) {
      changes[field] = chosen[field];
    }
  }
  return changes;
}

/** settingsWords is the window's status line. */
export function settingsWords(status: SettingsStatus, changed: boolean): string {
  if (status === "saving") {
    return "Saving…";
  }
  if (!changed) {
    return "No changes to save.";
  }
  return status === "failed" ? "Not saved. Try again." : "Change not saved yet.";
}

/** What saves answered for the projects of one read of the list. */
export type ProjectAnswers = {
  list: readonly Project[] | null;
  switches: Record<string, SavedSwitches>;
};

/** NO_ANSWERS is the page before any project was saved. */
export const NO_ANSWERS: ProjectAnswers = { list: null, switches: {} };

/** withAnswer keeps a save's answer over list, dropping the answers over an earlier read of it. */
export function withAnswer(
  answers: ProjectAnswers,
  list: readonly Project[],
  repository: string,
  answer: SavedSwitches,
): ProjectAnswers {
  const kept = answers.list === list ? answers.switches : {};
  // A null setting says the choices could not be read, so the last one answered still stands.
  const auto_merge = answer.auto_merge ?? kept[repository]?.auto_merge ?? null;
  const front_end = answer.front_end ?? kept[repository]?.front_end ?? null;
  return { list, switches: { ...kept, [repository]: { ...answer, auto_merge, front_end } } };
}

/**
 * answeredSwitches is each listed project's saved switches: what a save over this read of the list
 * answered, else what the list says. A newer read is the newer word, so it drops the answers.
 */
export function answeredSwitches(
  list: readonly Project[],
  answers: ProjectAnswers,
): ProjectSwitches[] {
  return switchesOf(list).map((project) => {
    const answer = answers.list === list ? answers.switches[project.repository] : undefined;
    return answer === undefined
      ? project
      : {
          ...project,
          auto_merge: answer.auto_merge ?? project.auto_merge,
          front_end: answer.front_end ?? project.front_end,
          clear_blockers: answer.clear_blockers,
        };
  });
}

/** withHeld is list, and the project whose window is open once a later read no longer lists it. */
export function withHeld(list: readonly Project[], held: Project | null): readonly Project[] {
  return held === null || list.some(({ repository }) => repository === held.repository)
    ? list
    : [...list, held];
}

type SaveSteps = {
  setStatus: (status: SettingsStatus) => void;
  // Whether the window this save was sent from is still open.
  current: () => boolean;
  close: () => void;
  // Takes the saved values the endpoint answered.
  answered: (switches: SavedSwitches) => void;
  // Runs after every save, made or not: a refused one may have saved the first of two settings, which
  // the reply does not say, so the list is read again.
  ended: () => void;
};

/**
 * saveProjectSettings sends one project's changed settings in one request: the window says it is
 * under way, then closes with the answer kept, or stays open and says it was not saved. A window
 * gone before the reply, as when the address moves on, stays gone.
 */
export async function saveProjectSettings(
  repository: string,
  changes: Chosen,
  steps: SaveSteps,
): Promise<void> {
  steps.setStatus("saving");
  let saved = false;
  try {
    const body = { repository, ...changes };
    const signal = AbortSignal.timeout(SAVE_DEADLINE_MS);
    steps.answered(await post("/api/projects/settings", body, isSavedSwitches, { signal }));
    saved = true;
  } catch (err: unknown) {
    console.error("projectSettingsNotSaved", err);
  }
  steps.ended();
  if (!steps.current()) {
    return;
  }
  if (saved) {
    steps.close();
  } else {
    steps.setStatus("failed");
  }
}
