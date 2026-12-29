import { useNavigate, useRouter } from "@tanstack/react-router";
import { useEffect, useRef, useState } from "react";
import { useKnownProject } from "../project-filter";
import type { Project, ProjectsRead } from "../project-list";
import { returnFocus } from "../projects-modal-state";
import { NO_ANSWERS, answeredSwitches, withAnswer, withHeld } from "./project-settings";
import type { Chosen, ProjectAnswers } from "./project-settings";
import type { ProjectSwitches, SavedSwitches } from "./project-switches";

declare module "@tanstack/react-router" {
  interface HistoryState {
    // Set on the entry a row adds to open its window, so the entry beneath it is Configuration's own.
    overConfiguration?: true;
  }
}

/** PROJECTS_TITLE_ID is the section's heading, which takes focus when the row it would go to is gone. */
export const PROJECTS_TITLE_ID = "config-projects";

/** projectRowId is the id of a project's row, which takes focus back from its settings window. */
export function projectRowId(repository: string): string {
  return `${PROJECTS_TITLE_ID}-${repository}`;
}

type ProjectWindowState = {
  // Each listed project with its saved values, null until the list is read.
  rows: ProjectSwitches[] | null;
  // The project whose settings window is open.
  open: ProjectSwitches | null;
  // Opens a project's window on a history entry of its own, so the browser's Back closes it.
  show: (repository: string) => void;
  // Takes the project off the address, and the window's own history entry with it.
  shut: () => void;
  answered: (repository: string, switches: SavedSwitches) => void;
  // Reads again what a save may have moved, given what it sent.
  ended: (changes: Chosen) => void;
};

// The page's own reads that a project's save moves.
type PageReads = { reloadConfig: () => void; reloadAutonomy: () => void };

/**
 * useProjectWindow opens the settings window of the listed project the address names, so a link can
 * open it and closing it leaves the page's own address. However it closes, focus goes to its row. A
 * project a later read drops stays open until its window is closed.
 */
export function useProjectWindow(
  { state, refresh }: ProjectsRead,
  { reloadConfig, reloadAutonomy }: PageReads,
): ProjectWindowState {
  const list = state.projects;
  const [held, setHeld] = useState<Project | null>(null);
  const [answers, setAnswers] = useState<ProjectAnswers>(NO_ANSWERS);
  const ready = state.status === "ready";
  const { known = null, choose } = useKnownProject(withHeld(list, held), ready);
  if (known !== held) {
    setHeld(known);
  }
  const navigate = useNavigate();
  const { history } = useRouter();
  const openRepository = known?.repository ?? null;
  const wasOpenRef = useRef<string | null>(null);
  useEffect(() => {
    const was = wasOpenRef.current;
    wasOpenRef.current = openRepository;
    if (openRepository === null && was !== null) {
      returnFocus([
        document.getElementById(projectRowId(was)),
        document.getElementById(PROJECTS_TITLE_ID),
      ]);
    }
  }, [openRepository]);
  // The list on screen when a reply lands, which may be newer than the one its save was sent over.
  const listRef = useRef(list);
  useEffect(() => {
    listRef.current = list;
  }, [list]);

  const rows = ready ? answeredSwitches(list, answers) : null;
  const listed = rows?.find(({ repository }) => repository === known?.repository);
  const dropped = known === null ? undefined : answeredSwitches([known], NO_ANSWERS)[0];

  return {
    rows,
    open: listed ?? dropped ?? null,
    show: (repository) => {
      void navigate({
        to: ".",
        search: { project: repository },
        state: { overConfiguration: true },
        resetScroll: false,
      });
    },
    shut: () => {
      // Opened from a link, the entry beneath is another page's, so the address is cleared in place.
      if (history.location.state.overConfiguration === true) {
        history.back();
      } else {
        choose(null);
      }
    },
    answered: (repository, switches) =>
      setAnswers((was) => withAnswer(was, listRef.current, repository, switches)),
    ended: (changes) => {
      refresh();
      // Every settings save clears the page's markers.
      reloadConfig();
      if (changes.auto_merge !== undefined || changes.front_end !== undefined) {
        reloadAutonomy();
      }
    },
  };
}
