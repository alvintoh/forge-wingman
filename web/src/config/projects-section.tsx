import { Chevron } from "../inbox/chevron";
import type { ProjectsState } from "../project-list";
import { StaleListLine } from "../stale-list";
import { projectWords } from "./project-switches";
import type { ProjectSwitches } from "./project-switches";
import { PROJECTS_TITLE_ID, projectRowId } from "./use-project-window";

type ProjectRowProps = {
  project: ProjectSwitches;
  mainOff: boolean;
  onOpen: (repository: string) => void;
};

// ProjectRow is one project's name over its saved settings in words, the whole row one button.
function ProjectRow({ project, mainOff, onOpen }: ProjectRowProps) {
  const words = projectWords(project, mainOff);
  return (
    <li className="border-hair not-first:-mt-px not-first:border-t">
      <button
        type="button"
        id={projectRowId(project.repository)}
        aria-haspopup="dialog"
        onClick={() => onOpen(project.repository)}
        className="flex min-h-15 w-full cursor-pointer items-center justify-between gap-3 py-2 text-left"
      >
        <span className="min-w-0">
          <span className="block text-body leading-5 font-semibold wrap-anywhere text-ink">
            {project.name}
          </span>{" "}
          {words !== "" && <span className="block text-label leading-5 text-ink2">{words}</span>}
        </span>
        <Chevron className="" />
      </button>
    </li>
  );
}

type ProjectsSectionProps = {
  status: ProjectsState["status"];
  // Each listed project with its saved values, null until the list is read.
  projects: readonly ProjectSwitches[] | null;
  // The page's Auto-merge switch shows Off, so a project's own has no effect.
  mainOff: boolean;
  // The list could not be read again, so a row may show an earlier value.
  stale: boolean;
  onOpen: (repository: string) => void;
};

/** ProjectsSection lists each project with its settings in words; a row opens its settings window. */
export function ProjectsSection({
  status,
  projects,
  mainOff,
  stale,
  onOpen,
}: ProjectsSectionProps) {
  return (
    <section
      aria-labelledby={PROJECTS_TITLE_ID}
      aria-busy={status === "loading"}
      className="border-t border-hair pt-3.5 pb-1 text-label leading-5"
    >
      <h2
        id={PROJECTS_TITLE_ID}
        tabIndex={-1}
        className="flex min-h-11 items-center text-body font-semibold text-ink"
      >
        Projects
      </h2>
      <p className="text-ink">Choose a project to change its settings.</p>
      {stale && <StaleListLine className="mt-2" />}
      {status === "loading" && (
        <p role="status" className="mt-3.5 pb-4 text-ink2">
          Reading the projects…
        </p>
      )}
      {status === "error" && (
        <p role="alert" className="mt-3.5 pb-4 text-ink2">
          The projects could not be read.
        </p>
      )}
      {projects !== null && projects.length === 0 && (
        <p className="mt-3.5 pb-4 text-ink2">No projects yet.</p>
      )}
      {projects !== null && projects.length > 0 && (
        <ul>
          {projects.map((project) => (
            <ProjectRow
              key={project.repository}
              project={project}
              mainOff={mainOff}
              onOpen={onOpen}
            />
          ))}
        </ul>
      )}
    </section>
  );
}
