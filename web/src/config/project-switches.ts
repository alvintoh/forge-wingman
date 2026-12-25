import { isBoolean, isString, nullable, shape } from "../autonomy/guard";
import { displayName } from "../project-list";
import type { Project } from "../project-list";

/** The settings a project holds, by the names the endpoint gives them. */
type ProjectField = "auto_merge" | "clear_blockers";

/** One project's saved or shown switches; null is a value the server did not answer. */
type SwitchValues = Record<ProjectField, boolean | null>;

/** SavedSwitches is the settings endpoint's answer: the project with both its saved values. */
export type SavedSwitches = SwitchValues & { repository: string };

/** ProjectSwitches is one listed project as the page names it, with its two switches. */
export type ProjectSwitches = SavedSwitches & { name: string };

/** ProjectSetting names one setting of one project: `auto_merge:acme/widgets`. */
export type ProjectSetting = `${ProjectField}:${string}`;

/** PROJECT_FIELDS is a project's settings in the order the page draws and saves them. */
export const PROJECT_FIELDS: readonly ProjectField[] = ["auto_merge", "clear_blockers"];

/** FIELD_NAMES is each setting's name on the page. */
export const FIELD_NAMES: Record<ProjectField, string> = {
  auto_merge: "Auto-merge",
  clear_blockers: "Clear blockers automatically",
};

/** isSavedSwitches narrows the settings endpoint's answer. */
export const isSavedSwitches = shape<SavedSwitches>({
  repository: isString,
  auto_merge: nullable(isBoolean),
  clear_blockers: nullable(isBoolean),
});

/** projectSetting is the setting that field is of the project listed under repository. */
export function projectSetting(field: ProjectField, repository: string): ProjectSetting {
  return `${field}:${repository}`;
}

/** isProjectSetting tells a project's setting from one of the page's own. */
export function isProjectSetting(setting: string): setting is ProjectSetting {
  return PROJECT_FIELDS.some((field) => setting.startsWith(`${field}:`));
}

/** settingParts is the field and the repository a project's setting names. */
export function settingParts(setting: ProjectSetting): {
  field: ProjectField;
  repository: string;
} {
  const field = setting.startsWith("auto_merge:") ? "auto_merge" : "clear_blockers";
  return { field, repository: setting.slice(field.length + 1) };
}

/** switchesOf is each listed project's switches, a value the server left out read as null. */
export function switchesOf(projects: readonly Project[]): ProjectSwitches[] {
  return projects.map(({ repository, auto_merge, clear_blockers }) => ({
    repository,
    name: displayName(repository, projects),
    auto_merge: auto_merge ?? null,
    clear_blockers: clear_blockers ?? null,
  }));
}

/** settingsOf is every setting of every listed project, in page order. */
export function settingsOf(projects: readonly ProjectSwitches[]): ProjectSetting[] {
  return projects.flatMap(({ repository }) =>
    PROJECT_FIELDS.map((field) => projectSetting(field, repository)),
  );
}

/** settingName is a project's setting in the words that report a save. */
export function settingName(setting: ProjectSetting, projects: readonly ProjectSwitches[]): string {
  const { field, repository } = settingParts(setting);
  const project = projects.find((listed) => listed.repository === repository);
  return `${FIELD_NAMES[field]} for ${project?.name ?? repository}`;
}
