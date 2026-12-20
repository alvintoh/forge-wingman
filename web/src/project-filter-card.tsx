import { useId, useState } from "react";
import { captionClass } from "./caption";
import { DisclosureRow } from "./disclosure-row";
import { AllProjectsRow, RadioChoice } from "./filter-radio";
import { foldWithChosen } from "./project-fold";
import { displayName, type Project, type ProjectsState } from "./project-list";
import { sameRepository } from "./project-search";
import { NO_PROJECT_LISTED, ProjectStateChip, ProjectsHeading, ProjectsPanels } from "./projects";

type RowProps = {
  project: Project;
  // How the row names the project: its tooltip and its radio's name read the same.
  name: string;
  checked: boolean;
  onChoose: (repository: string) => void;
};

function ProjectRow({ project, name, checked, onChoose }: RowProps) {
  const nameId = useId();
  return (
    <li role="none" className="relative flex min-h-13 items-center gap-3 border-t border-hair pl-8">
      <RadioChoice
        labelledBy={nameId}
        checked={checked}
        onChoose={() => onChoose(project.repository)}
        bulletClass="top-1/2 -translate-y-1/2"
      >
        {/* The name's tooltip, in the radio over it: on the radio it would be read twice. */}
        <span
          aria-hidden="true"
          title={name}
          className="absolute inset-y-0 right-padx left-[calc(var(--spacing-padx)+2rem)]"
        />
      </RadioChoice>
      {/* The name takes the room, so every row's chip ends on the card's inner edge. */}
      <span id={nameId} className="mr-auto min-w-0 truncate text-body font-semibold text-ink">
        {name}
      </span>
      <ProjectStateChip project={project} />
    </li>
  );
}

type RowsProps = {
  state: ProjectsState;
  // The listed project the filter is on, or undefined for all of them.
  known: Project | undefined;
  onChoose: (repository: string | null) => void;
};

const FILTER_PROJECTS = 3;

/**
 * ProjectFilterRows is the filter's radio list: All projects first, then the first three projects
 * and the chosen one when it ranks lower, with a link that opens the rest in place whenever more
 * projects exist than are listed, a project chosen or not. The chosen project holds the filled dot
 * among the others, so switching is one tap.
 */
export function ProjectFilterRows({ state, known, onChoose }: RowsProps) {
  const [open, setOpen] = useState(false);
  const folds = state.projects.length > FILTER_PROJECTS;
  if (!folds && open) {
    setOpen(false);
  }
  const listed =
    folds && !open ? foldWithChosen(state.projects, FILTER_PROJECTS, known) : state.projects;
  return (
    <>
      {listed.length === 0 ? (
        <p className="flex min-h-13 items-center text-body">{NO_PROJECT_LISTED}</p>
      ) : (
        <ul role="radiogroup" aria-label="Project filter">
          <li role="none">
            <AllProjectsRow checked={known === undefined} onChoose={() => onChoose(null)} />
          </li>
          {listed.map((project) => (
            <ProjectRow
              key={project.repository}
              project={project}
              name={displayName(project.repository, state.projects)}
              checked={known !== undefined && sameRepository(project.repository, known.repository)}
              onChoose={onChoose}
            />
          ))}
        </ul>
      )}
      {folds && (
        <DisclosureRow
          open={open}
          label={`Show all ${state.projects.length} projects`}
          onClick={() => setOpen((was) => !was)}
          className="pl-8"
        />
      )}
    </>
  );
}

type ProjectFilterColumnProps = RowsProps & {
  retry: () => void;
  className?: string;
  // Whether the PROJECTS caption sits above the card, hidden from the split width so the column
  // starts with its card or sentence; otherwise the card opens with the caption inside it.
  captionAbove?: boolean;
  // How many rows of the page's desktop grid this column spans so the sticky card stays in view.
  rowSpan?: 1 | 2 | 3;
};

const WIDE_HIDDEN = "@[51.25rem]:hidden";
const GAP_UNDER_CAPTION = "mt-4";
const WIDE_NO_GAP = "@[51.25rem]:mt-0";
const UNDER_CARD_CAPTION = "mt-2";
const STICKY = "@[51.25rem]:sticky @[51.25rem]:top-0 @[51.25rem]:self-start";
const ROW_SPAN = {
  1: "",
  2: "@[51.25rem]:row-span-2",
  3: "@[51.25rem]:row-span-3",
} as const;

/**
 * ProjectFilterColumn is a card holding the filter's radio list (ProjectFilterRows) that narrows a
 * page to one project, under its PROJECTS caption. From the split width it sticks at the top of
 * the viewport, and spans the page grid rows the caller names.
 */
export function ProjectFilterColumn({
  state,
  retry,
  known,
  onChoose,
  className,
  captionAbove = false,
  rowSpan = 1,
}: ProjectFilterColumnProps) {
  const headingId = useId();
  const rows = <ProjectFilterRows state={state} known={known} onChoose={onChoose} />;
  const classes = [STICKY, ROW_SPAN[rowSpan], className].filter(Boolean).join(" ");
  if (captionAbove) {
    const gap = `${GAP_UNDER_CAPTION} ${WIDE_NO_GAP}`;
    return (
      <section aria-labelledby={headingId} className={classes}>
        <ProjectsHeading id={headingId} className={WIDE_HIDDEN} />
        <ProjectsPanels state={state} retry={retry} className={gap}>
          {/* The card ends 6px under its last row, less its 1px edge. */}
          <div className={`card-frame ${gap} pb-1.25 max-sm:-mx-2.5`}>{rows}</div>
        </ProjectsPanels>
      </section>
    );
  }
  // The card holds its caption in every state, so it ends 24px under a status line or the Try
  // again pill, as it starts 24px over the caption, and 6px under its last row, less its 1px edge.
  return (
    <section aria-labelledby={headingId} className={`card-frame pt-6 max-sm:-mx-2.5 ${classes}`}>
      <h2 id={headingId} className={`${captionClass} text-ink2`}>
        projects
      </h2>
      <ProjectsPanels state={state} retry={retry} className={`${UNDER_CARD_CAPTION} pb-6`}>
        <div className={`${UNDER_CARD_CAPTION} pb-1.25`}>{rows}</div>
      </ProjectsPanels>
    </section>
  );
}
