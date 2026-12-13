/**
 * whenShut runs onShut for a dialog's close event only while the dialog is shut: the event is queued
 * after the dialog closes, so it can land after the dialog was opened again.
 */
export function whenShut(dialog: { open: boolean } | null, onShut: () => void): void {
  if (dialog?.open !== true) {
    onShut();
  }
}
