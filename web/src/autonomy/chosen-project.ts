import { sameRepository } from "../project-search";
import { isProjectMerges, isRewrite } from "./guard";
import type { AutonomyView, MergeState, ProjectMerge, Tile } from "./types";

export type ProjectState = Pick<ProjectMerge, "effective" | "reason">;

/** A project's own auto-merge state, and its trailing window, undefined where it has no measured PR. */
export type ChosenProject = ProjectState & { tile: Tile | undefined };

/** unlistedProject is the state of a project the answer does not list: off, for the hold on every project if there is one. */
export function unlistedProject({ reason }: MergeState): ProjectState {
  return { effective: false, reason: reason === "on" ? "repository-off" : reason };
}

/** chosenProject reads repository's own state and trailing window from the page's pooled read. */
export function chosenProject(view: AutonomyView, repository: string): ChosenProject {
  const listed = isProjectMerges(view.auto_merge_projects)
    ? view.auto_merge_projects.find((project) => sameRepository(project.repository, repository))
    : undefined;
  const row = isRewrite(view.rewrite)
    ? view.rewrite.by_repo.find((repo) => sameRepository(repo.repo, repository))
    : undefined;
  const { effective, reason } = listed ?? unlistedProject(view.auto_merge);
  return { effective, reason, tile: row?.tiles[0] };
}
