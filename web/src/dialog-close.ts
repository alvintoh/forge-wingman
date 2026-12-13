/**
 * whenShut runs onShut for a dialog's close event only while the dialog is shut: the event is queued
 * after the dialog closes, so it can land after the dialog was opened again.
 */
export function whenShut(dialog: { open: boolean } | null, onShut: () => void): void {
  if (dialog?.open !== true) {
    onShut();
  }
}

type Box = { left: number; right: number; top: number; bottom: number };

/**
 * pressedScrim says whether a press that landed on a modal dialog element itself fell outside its
 * box, on the scrim; inside it is a press on the dialog's own padding or border.
 */
export function pressedScrim(box: Box, x: number, y: number): boolean {
  return x < box.left || x > box.right || y < box.top || y > box.bottom;
}

/** The parts of a click on a dialog the scrim check reads. */
export type ScrimClick = {
  target: unknown;
  currentTarget: { getBoundingClientRect: () => Box };
  clientX: number;
  clientY: number;
};

/**
 * closeOnScrim calls close for a click on a modal dialog's scrim: a press on anything inside the
 * panel targets that element, not the dialog.
 */
export function closeOnScrim(event: ScrimClick, close: () => void): void {
  if (event.target !== event.currentTarget) {
    return;
  }
  if (pressedScrim(event.currentTarget.getBoundingClientRect(), event.clientX, event.clientY)) {
    close();
  }
}

/**
 * The attribute a modal dialog carries so the page behind it does not scroll while it is open:
 * index.css hides the root's overflow while a dialog bearing it is open.
 */
export const LOCK_SCROLL = { "data-lock-scroll": "" } as const;
