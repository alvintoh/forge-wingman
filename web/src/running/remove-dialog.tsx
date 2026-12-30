import { useEffect, useId, useRef } from "react";
import { createPortal } from "react-dom";
import { ActionButton, ButtonPair } from "../action-button";
import { LOCK_SCROLL } from "../dialog-close";
import type { RunningRun } from "./run";

const RUNNING_WORDS = "The build stops and its unsaved work is lost. Its ticket goes on hold.";
const ENDED_WORDS = "This build has already ended. Its ticket goes on hold.";

type DialogProps = {
  run: RunningRun | null;
  onClose: () => void;
  onConfirm: (run: RunningRun) => void;
};

// RemoveDialog confirms removing one run from the running list. It opens when run is set; REMOVE
// hands the run to onConfirm and closes it, and Escape and BACK close it without one. A build the
// dispatcher recorded as already ended says so instead of warning that its work is lost.
export function RemoveDialog({ run, onClose, onConfirm }: DialogProps) {
  const dialogRef = useRef<HTMLDialogElement>(null);
  const backRef = useRef<HTMLButtonElement>(null);
  const titleId = useId();
  const whoId = useId();
  const wordsId = useId();

  useEffect(() => {
    const dialog = dialogRef.current;
    if (dialog === null) {
      return;
    }
    if (run === null) {
      if (dialog.open) {
        dialog.close();
      }
      return;
    }
    if (!dialog.open) {
      dialog.showModal();
    }
    backRef.current?.focus();
  }, [run]);

  function handleClose() {
    if (dialogRef.current?.open !== true) {
      onClose();
    }
  }

  function back() {
    dialogRef.current?.close();
  }

  function confirm() {
    if (run !== null) {
      onConfirm(run);
    }
    dialogRef.current?.close();
  }

  if (run === null) {
    return null;
  }

  return createPortal(
    <dialog
      ref={dialogRef}
      {...LOCK_SCROLL}
      aria-labelledby={titleId}
      aria-describedby={`${whoId} ${wordsId}`}
      onClose={handleClose}
      className="m-auto max-h-dvh w-full max-w-[min(28.75rem,calc(100dvw-2rem))] overflow-auto rounded-card border border-hair bg-card px-6.25 pt-7.25 pb-5.25 text-ink backdrop:bg-ink/45"
    >
      {run !== null && (
        <>
          <h2 id={titleId} className="text-head leading-6 font-semibold">
            Remove this build?
          </h2>
          <p id={whoId} className="mt-1.75 text-label leading-5 font-semibold wrap-break-word">
            {run.repo} · {run.ticket}
          </p>
          <p
            id={wordsId}
            className="mt-3.5 border-t border-hair pt-3 text-label leading-4.5 wrap-break-word text-ink2"
          >
            {run.stage_ended === true ? ENDED_WORDS : RUNNING_WORDS}
          </p>
          <ButtonPair
            back={<ActionButton ref={backRef} kind="secondary" label="BACK" onClick={back} />}
            action={<ActionButton kind="destructive" label="REMOVE" onClick={confirm} />}
          />
        </>
      )}
    </dialog>,
    document.body,
  );
}
