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
