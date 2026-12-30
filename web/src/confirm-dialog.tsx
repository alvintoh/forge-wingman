import { useEffect, useId, useRef } from "react";
import { createPortal } from "react-dom";
import { ActionButton, ButtonPair } from "./action-button";
import { whenShut } from "./dialog-close";

type DialogProps = {
  // Each opening is a new object, so the same row opened again is a change; null shuts the dialog.
  opening: object | null;
  // Its question, the run it is of, and what happens.
  title: string;
  who: string;
  words: string;
  onClose: () => void;
  onConfirm: () => void;
  // Attributes for the dialog element.
  marks?: Record<string, string>;
};

/**
 * RemoveConfirm asks before a run is removed. It opens on BACK; REMOVE calls onConfirm and closes it,
 * and Escape and BACK close it without one. The browser hands the focus back as it closes.
 */
export function RemoveConfirm(props: DialogProps) {
  const { opening, title, who, words, onClose, onConfirm, marks } = props;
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
    if (opening === null) {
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
  }, [opening]);

  function back() {
    dialogRef.current?.close();
  }

  function confirm() {
    onConfirm();
    dialogRef.current?.close();
  }

  // In the body, so a section moving between columns never takes an open modal with it.
  return createPortal(
    <dialog
      ref={dialogRef}
      {...marks}
      aria-labelledby={titleId}
      aria-describedby={`${whoId} ${wordsId}`}
      onClose={() => whenShut(dialogRef.current, onClose)}
      className="m-auto max-h-dvh w-full max-w-[min(28.75rem,calc(100dvw-2rem))] overflow-auto rounded-card border border-hair bg-card px-6.25 pt-7.25 pb-5.25 text-ink backdrop:bg-ink/45"
    >
      {opening !== null && (
        <>
          <h2 id={titleId} className="text-head leading-6 font-semibold">
            {title}
          </h2>
          <p id={whoId} className="mt-1.75 text-label leading-5 font-semibold wrap-break-word">
            {who}
          </p>
          <p
            id={wordsId}
            className="mt-3.5 border-t border-hair pt-3 text-label leading-4.5 wrap-break-word text-ink2"
          >
            {words}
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
