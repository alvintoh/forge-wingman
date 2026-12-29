import { isBoolean, isString, nullable, shape } from "../autonomy/guard";
import { displayName } from "../project-list";
import type { Project } from "../project-list";

/** The settings a project holds, by the names the endpoint gives them. */
export type ProjectField = "auto_merge" | "front_end" | "clear_blockers";

/** One project's saved or shown switches; null is a value the server did not answer. */
type SwitchValues = Record<ProjectField, boolean | null>;

/** SavedSwitches is the settings endpoint's answer: the project with its saved values. */
export type SavedSwitches = SwitchValues & { repository: string };

/** ProjectSwitches is one listed project as the page names it, with its three switches. */
export type ProjectSwitches = SavedSwitches & { name: string };

/** PROJECT_FIELDS is a project's settings in the order the page draws them. */
export const PROJECT_FIELDS: readonly ProjectField[] = [
  "auto_merge",
  "front_end",
  "clear_blockers",
];

/** ROW_FIELDS are the settings a project's row on Configuration writes in words. */
const ROW_FIELDS: readonly ProjectField[] = ["auto_merge", "clear_blockers"];

/** FIELD_NAMES is each setting's name on the page. */
export const FIELD_NAMES: Record<ProjectField, string> = {
  auto_merge: "Auto-merge",
  front_end: "Front-end changes",
  clear_blockers: "Auto-clear blockers and mark merged tickets Done",
};

/** isSavedSwitches narrows the settings endpoint's answer. */
export const isSavedSwitches = shape<SavedSwitches>({
  repository: isString,
  auto_merge: nullable(isBoolean),
  front_end: nullable(isBoolean),
  clear_blockers: nullable(isBoolean),
});

/** switchesOf is each listed project's switches, a value the server left out read as null. */
export function switchesOf(projects: readonly Project[]): ProjectSwitches[] {
  return projects.map(({ repository, auto_merge, front_end, clear_blockers }) => ({
    repository,
    name: displayName(repository, projects),
    auto_merge: auto_merge ?? null,
    front_end: front_end ?? null,
    clear_blockers: clear_blockers ?? null,
  }));
}

/** noEffect says whether a project's own Auto-merge is on while the page's switch shows Off. */
export function noEffect({ auto_merge }: SwitchValues, mainOff: boolean): boolean {
  return auto_merge === true && mainOff;
}

/** projectWords is a project's settings in one line; one the server did not say is left out. */
export function projectWords(project: SwitchValues, mainOff: boolean): string {
  return ROW_FIELDS.filter((field) => project[field] !== null)
    .map((field) => {
      const held = field === "auto_merge" && noEffect(project, mainOff) ? " (off above)" : "";
      return `${FIELD_NAMES[field]} ${project[field] === true ? "on" : "off"}${held}`;
    })
    .join(", ");
}
