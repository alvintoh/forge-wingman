import type { ProjectsState } from "../project-list";
import { FIELD_NAMES, PROJECT_FIELDS, projectSetting } from "./project-switches";
import type { ProjectSetting, ProjectSwitches } from "./project-switches";
import { SwitchRow } from "./switch";

const TITLE_ID = "config-projects";

type ProjectRowsProps = {
  project: ProjectSwitches;
  // The main Auto-merge switch shows Off, so the project's own has no effect.
  mainOff: boolean;
  disabled: boolean;
  onToggle: (setting: ProjectSetting) => void;
};

/** ProjectRows is one project's name over its two switches. */
function ProjectRows({ project, mainOff, disabled, onToggle }: ProjectRowsProps) {
  const nameId = `${TITLE_ID}-${project.repository}`;
  return (
    <li>
      <h3 id={nameId} className="text-label leading-5 font-semibold wrap-anywhere text-ink">
        {project.name}
      </h3>
      {PROJECT_FIELDS.map((field) => (
        <SwitchRow
          key={field}
          name={FIELD_NAMES[field]}
          level="h4"
          groupId={nameId}
          on={project[field]}
          disabled={disabled}
          onToggle={() => onToggle(projectSetting(field, project.repository))}
        >
          {field === "auto_merge" && mainOff && project.auto_merge === true
            ? "No effect while Auto-merge above is off."
            : null}
        </SwitchRow>
      ))}
    </li>
  );
}

type ProjectsSectionProps = {
  status: ProjectsState["status"];
  // Each listed project with the values its switches show, null until the list is read.
  projects: readonly ProjectSwitches[] | null;
  mainOff: boolean;
  disabled: boolean;
  onToggle: (setting: ProjectSetting) => void;
};

/**
 * ProjectsSection says what a project's two switches do, then lists each project with them. A
 * switch saves nothing; the page's one SAVE saves it.
 */
export function ProjectsSection({
  status,
  projects,
  mainOff,
  disabled,
  onToggle,
}: ProjectsSectionProps) {
  return (
    <section
      aria-labelledby={TITLE_ID}
      aria-busy={status === "loading"}
      className="border-t border-hair pt-3.5 pb-5 text-label leading-5"
    >
      <h2 id={TITLE_ID} className="flex min-h-11 items-center text-body font-semibold text-ink">
        Projects
      </h2>
      <div className="space-y-1 text-ink">
        <p>Auto-merge lets a project's own PRs merge themselves, while Auto-merge above is on.</p>
        <p>
          Clear blockers automatically also starts what a started ticket depends on, in any phase or
          none, and marks it Done once its PR is merged and nothing is left to check by hand. Off,
          both are yours to do.
        </p>
        <p className="text-ink2">
          An open blocker is never skipped, and the run and budget limits still apply.
        </p>
      </div>
      {status === "loading" && (
        <p role="status" className="mt-3.5 text-ink2">
          Reading the projects…
        </p>
      )}
      {status === "error" && (
        <p role="alert" className="mt-3.5 text-ink2">
          The projects could not be read.
        </p>
      )}
      {projects !== null && projects.length === 0 && (
        <p className="mt-3.5 text-ink2">No projects yet.</p>
      )}
      {projects !== null && projects.length > 0 && (
        <ul className="mt-3.5 space-y-4">
          {projects.map((project) => (
            <ProjectRows
              key={project.repository}
              project={project}
              mainOff={mainOff}
              disabled={disabled}
              onToggle={onToggle}
            />
          ))}
        </ul>
      )}
    </section>
  );
}
