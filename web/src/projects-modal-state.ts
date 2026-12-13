/** The address that opens the Projects modal over the Overview; main.tsx declares its route. */
export const PROJECTS_PATH = "/projects";

/**
 * The Projects modal: whether it is open, whether the address it last followed was /projects, and
 * the line a removal leaves under its title ("" for none).
 */
export type ModalPlace = { open: boolean; atProjects: boolean; removed: string };

/**
 * followAddress opens the modal when the address arrives at /projects and closes it when the address
 * leaves; while the address stays put the modal keeps its state, so See all opens it at `/`.
 */
export function followAddress(place: ModalPlace, atProjects: boolean): ModalPlace {
  if (place.atProjects === atProjects) {
    return place;
  }
  return { open: atProjects, atProjects, removed: "" };
}

/** shutModal closes the modal and drops a removal's line, so the next opening starts without it. */
export function shutModal(place: ModalPlace): ModalPlace {
  return { ...place, open: false, removed: "" };
}

/** noteRemoval puts a removal's line under the title. */
export function noteRemoval(place: ModalPlace, words: string): ModalPlace {
  return { ...place, removed: words };
}

type CloseSteps = {
  shut: () => void;
  // Takes the address back to the Overview's own.
  leave: () => void;
  refocus: () => void;
};

/**
 * closeProjects shuts the modal, leaves /projects for `/` when the modal was opened there, and hands
 * focus back to the Overview.
 */
export function closeProjects(atProjects: boolean, steps: CloseSteps): void {
  steps.shut();
  if (atProjects) {
    steps.leave();
  }
  steps.refocus();
}

type Focusable = { focus: () => void };

/**
 * returnFocus focuses the first target on the page: See all, else the PROJECTS heading (no project
 * is listed), else the Overview's title (the section waits on the inbox's first read).
 */
export function returnFocus(targets: readonly (Focusable | null)[]): void {
  targets.find((target) => target !== null)?.focus();
}

type ModalDialog = { open: boolean; showModal: () => void; close: () => void };

/**
 * syncModal makes the dialog match `open`: shown as a modal with focus on its title (APG: a long
 * list starts on a static element at its head), or closed.
 */
export function syncModal(dialog: ModalDialog | null, open: boolean, focusTitle: () => void): void {
  if (dialog === null) {
    return;
  }
  if (!open) {
    if (dialog.open) {
      dialog.close();
    }
    return;
  }
  if (!dialog.open) {
    dialog.showModal();
  }
  focusTitle();
}

/** scrolledUnder says whether the list has moved under the title row, which then draws its edge. */
export function scrolledUnder(scrollTop: number): boolean {
  return scrollTop > 0;
}
