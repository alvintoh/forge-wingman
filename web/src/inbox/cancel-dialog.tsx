import { useEffect, useId, useRef } from "react";
import { createPortal } from "react-dom";
import { ActionButton, ButtonPair } from "../action-button";
import { type Opened, listDialog } from "./keyboard";
import { type InboxRun, parsePull } from "./run";

const WITH_PR_WORDS = "It leaves this list. Its pull request stays open on GitHub, unchanged.";
const WITHOUT_PR_WORDS = "It leaves this list. Nothing else changes.";

type DialogProps = {
  opened: Opened | null;
  onClose: () => void;
  onConfirm: (run: InboxRun) => void;
};

// CancelDialog confirms one removal from the inbox. It opens when `opened` is set; REMOVE hands the
// run to onConfirm and closes it, and Escape and BACK close it without one.
export function CancelDialog({ opened, onClose, onConfirm }: DialogProps) {
  const dialogRef = useRef<HTMLDialogElement>(null);
  const backRef = useRef<HTMLButtonElement>(null);
  const titleId = useId();
  const whoId = useId();
  const wordsId = useId();
  const run = opened?.run ?? null;

  useEffect(() => {
    const dialog = dialogRef.current;
    if (dialog === null) {
      return;
    }
    if (opened === null) {
      if (dialog.open) {
        dialog.close();
      }
      return;
    }
    if (!dialog.open) {
      dialog.showModal();
    }
    // Under 600px the pair stacks with the action first, so the browser's pick would be REMOVE.
    backRef.current?.focus();
  }, [opened]);

  // The close event is queued after the dialog closes, so it can land after the sheet opened the
  // dialog again; only a close that left the dialog shut is one.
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

  // In the body, so the inbox section moving between columns never takes an open modal with it.
  return createPortal(
    <dialog
      ref={dialogRef}
      {...listDialog}
      aria-labelledby={titleId}
      aria-describedby={`${whoId} ${wordsId}`}
      onClose={handleClose}
      className="m-auto max-h-dvh w-full max-w-[min(28.75rem,calc(100dvw-2rem))] overflow-auto rounded-card border border-hair bg-card px-6.25 pt-7.25 pb-5.25 text-ink backdrop:bg-ink/45"
    >
      {run !== null && (
        <>
          <h2 id={titleId} className="text-head leading-6 font-semibold">
            Remove this run?
          </h2>
          <p id={whoId} className="mt-1.75 text-label leading-5 font-semibold wrap-break-word">
            {run.repo} · {run.ticket}
          </p>
          <p
            id={wordsId}
            className="mt-3.5 border-t border-hair pt-3 text-label leading-4.5 wrap-break-word text-ink2"
          >
            {parsePull(run.pr_url) === null ? WITHOUT_PR_WORDS : WITH_PR_WORDS}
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
