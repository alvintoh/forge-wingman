import { useId, useState } from "react";
import { ProjectFilterRows } from "./project-filter-card";
import { displayName, type Project, type ProjectsState } from "./project-list";
import { ProjectsPanels } from "./projects";

type ProjectFilterDisclosureProps = {
  state: ProjectsState;
  retry: () => void;
  // The listed project the filter is on, or undefined for all of them.
  known: Project | undefined;
  onChoose: (repository: string | null) => void;
  className?: string;
};

/**
 * ProjectFilterDisclosure is the phone's project filter, at the top of the page above what it
 * narrows: a closed card that opens the filter's radio list in place and closes on a choice.
 */
export function ProjectFilterDisclosure(props: ProjectFilterDisclosureProps) {
  const listId = useId();
  const [open, setOpen] = useState(false);
  return (
    <ProjectFilterDisclosureCard
      {...props}
      open={open}
      listId={listId}
      onToggle={() => setOpen((was) => !was)}
      onClose={() => setOpen(false)}
    />
  );
}

type CardProps = ProjectFilterDisclosureProps & {
  open: boolean;
  // The id of the radio list's region, which the row controls.
  listId: string;
  onToggle: () => void;
  onClose: () => void;
};

/**
 * ProjectFilterDisclosureCard draws the disclosure open or closed: one 52px row reading "Project"
 * and the current choice with a down chevron, and open, the radio list in the same card under a
 * rule, with the chevron turned up. Choosing a row closes it.
 */
export function ProjectFilterDisclosureCard({
  state,
  retry,
  known,
  onChoose,
  className = "",
  open,
  listId,
  onToggle,
  onClose,
}: CardProps) {
  const choice =
    known === undefined ? "All projects" : displayName(known.repository, state.projects);
  return (
    <div className={`card-frame max-sm:-mx-2.5 ${className}`}>
      {/* The row spans the card's padding, so the whole card is the target while it is closed. */}
      <button
        type="button"
        aria-expanded={open}
        aria-controls={listId}
        onClick={onToggle}
        className="-mx-padx flex min-h-13 w-[calc(100%+2*var(--spacing-padx))] cursor-pointer items-center gap-2.5 rounded-tile px-padx text-left text-body focus-visible:outline-offset-[-7.5px]"
      >
        <span className="text-ink2">Project</span>
        <span className="min-w-0 flex-1 truncate font-semibold text-ink">{choice}</span>
        {/* The drawn chevron: 10 by 5, pointing down while closed and up while open. */}
        <svg
          aria-hidden="true"
          width="10"
          height="5"
          viewBox="0 0 10 5"
          className={`mr-px shrink-0 overflow-visible text-ink2 ${open ? "rotate-180" : ""}`}
        >
          <path
            d="M0 0l5 5l5 -5"
            fill="none"
            stroke="currentColor"
            strokeWidth="1.75"
            strokeLinecap="round"
            strokeLinejoin="round"
          />
        </svg>
      </button>
      {/* The list ends 6px over the card's edge, less its 1px border, as the filter card does. */}
      <div id={listId} hidden={!open} className="border-t border-hair pb-1.25">
        {open && (
          <ProjectsPanels state={state} retry={retry} className="py-4">
            <ProjectFilterRows
              state={state}
              known={known}
              onChoose={(repository) => {
                onClose();
                onChoose(repository);
              }}
            />
          </ProjectsPanels>
        )}
      </div>
    </div>
  );
}
