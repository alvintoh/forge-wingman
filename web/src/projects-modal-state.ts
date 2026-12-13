/** The address that opens the Projects modal over the Overview; main.tsx declares its route. */
export const PROJECTS_PATH = "/projects";

/** Whether the Projects modal is open, and whether the address it last followed was /projects. */
export type ModalPlace = { open: boolean; atProjects: boolean };

/**
 * followAddress opens the modal when the address arrives at /projects and closes it when the address
 * leaves; while the address stays put the modal keeps its state, so See all opens it at `/`.
 */
export function followAddress(place: ModalPlace, atProjects: boolean): ModalPlace {
  if (place.atProjects === atProjects) {
    return place;
  }
  return { open: atProjects, atProjects };
}

type CloseSteps = {
  shut: () => void;
  // Takes the address back to the Overview's own.
  leave: () => void;
  refocus: () => void;
};

/**
 * closeProjects shuts the modal, leaves /projects for `/` when the modal was opened there, and hands
 * focus back to See all.
 */
export function closeProjects(atProjects: boolean, steps: CloseSteps): void {
  steps.shut();
  if (atProjects) {
    steps.leave();
  }
  steps.refocus();
}

/** scrolledUnder says whether the list has moved under the title row, which then draws its edge. */
export function scrolledUnder(scrollTop: number): boolean {
  return scrollTop > 0;
}
