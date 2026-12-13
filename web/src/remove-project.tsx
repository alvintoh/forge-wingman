import { useEffect, useId, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { ActionButton, ButtonPair } from "./action-button";
import { whenShut } from "./dialog-close";
import type { Project } from "./project-list";
import { type RemovalStatus, NOT_REMOVED, removalWords, removeProject } from "./remove-state";

type ConfirmProps = {
  repository: string;
  words: string;
  status: RemovalStatus;
  titleId: string;
  whoId: string;
  wordsId: string;
  backRef: React.Ref<HTMLButtonElement>;
  actionRef: React.Ref<HTMLButtonElement>;
  onBack: () => void;
  onConfirm: () => void;
};

/** RemoveConfirm is the confirm's content, in the cancel confirm's layout. */
export function RemoveConfirm(props: ConfirmProps) {
  const {
    repository,
    words,
    status,
    titleId,
    whoId,
    wordsId,
    backRef,
    actionRef,
    onBack,
    onConfirm,
  } = props;
  const removing = status === "removing";
  return (
    <>
      <h2 id={titleId} className="text-head leading-6 font-semibold">
        Remove this project?
      </h2>
      <p id={whoId} className="mt-1.75 text-label leading-5 font-semibold wrap-break-word">
        {repository}
      </p>
      <p
        id={wordsId}
        className="mt-3.5 border-t border-hair pt-3 text-label leading-4.5 text-pretty wrap-break-word text-ink2"
      >
        {words}
      </p>
      {status === "failed" && (
        <p role="alert" className="mt-2.5 text-label leading-4.5 text-pretty text-stop">
          {NOT_REMOVED}
        </p>
      )}
      <ButtonPair
        back={<ActionButton ref={backRef} kind="secondary" label="BACK" onClick={onBack} />}
        action={
          <ActionButton
            ref={actionRef}
            kind="destructive"
            label={removing ? "REMOVING..." : "REMOVE PROJECT"}
            disabled={removing}
            onClick={onConfirm}
          />
        }
      />
    </>
  );
}

type DialogProps = {
  open: boolean;
  project: Project;
  onClose: () => void;
  // Called with whether the confirm was still open when the removal was made.
  onRemoved: (stillOpen: boolean) => void;
};

/**
 * RemoveProjectDialog confirms removing one project. It opens when `open` turns true with BACK
 * focused; Escape and BACK close it without a removal, and a removal made closes it.
 */
export function RemoveProjectDialog({ open, project, onClose, onRemoved }: DialogProps) {
  const dialogRef = useRef<HTMLDialogElement>(null);
  const backRef = useRef<HTMLButtonElement>(null);
  const actionRef = useRef<HTMLButtonElement>(null);
  // Counts the closes, so a refusal is shown only in the confirm it was sent from.
  const attemptRef = useRef(0);
  const titleId = useId();
  const whoId = useId();
  const wordsId = useId();
  const [status, setStatus] = useState<RemovalStatus>("idle");

  useEffect(() => {
    const dialog = dialogRef.current;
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
    // Under 600px the pair stacks with the action first, so the browser's pick would be the action.
    backRef.current?.focus();
  }, [open]);

  // The action had focus and was disabled while the removal was out, which drops focus to the page;
  // a refusal hands it back so the owner can try again from where they were.
  useEffect(() => {
    if (status === "failed") {
      actionRef.current?.focus();
    }
  }, [status]);

  function handleClose() {
    whenShut(dialogRef.current, () => {
      attemptRef.current += 1;
      setStatus("idle");
      onClose();
    });
  }

  function confirm() {
    const attempt = attemptRef.current;
    void removeProject(project.repository, {
      setStatus,
      current: () => attemptRef.current === attempt,
      close: () => dialogRef.current?.close(),
      removed: onRemoved,
    });
  }

  // In the body, so the card moving between columns never takes an open modal with it.
  return createPortal(
    <dialog
      ref={dialogRef}
      aria-labelledby={titleId}
      aria-describedby={`${whoId} ${wordsId}`}
      onClose={handleClose}
      className="m-auto max-h-dvh w-full max-w-[min(28.75rem,calc(100dvw-2rem))] overflow-auto rounded-card border border-hair bg-card px-6.25 pt-7.25 pb-5.25 text-ink backdrop:bg-ink/45"
    >
      {open && (
        <RemoveConfirm
          repository={project.repository}
          words={removalWords(project)}
          status={status}
          titleId={titleId}
          whoId={whoId}
          wordsId={wordsId}
          backRef={backRef}
          actionRef={actionRef}
          onBack={() => dialogRef.current?.close()}
          onConfirm={confirm}
        />
      )}
    </dialog>,
    document.body,
  );
}
