import { useEffect, useId, useRef, useState } from "react";
import { CloseButton } from "./close-button";
import { pressedScrim, whenShut } from "./dialog-close";
import { pageTitleClass } from "./page-title";
import { scrolledUnder } from "./projects-modal-state";

// A phone (under 768px) gets a sheet the viewport's width, 12px under its top so the dimmed
// Overview shows above it, down to its foot. From 768px it is a dialog 720px wide, centred, at
// most the viewport less 24px above and below. The surface is the page ground, so the projects card
// inside it reads as the page's own card, not a card in a card.
const SHEET =
  "mx-0 mt-3 mb-0 h-[calc(100dvh-0.75rem)] max-h-none w-full max-w-none md:m-auto md:h-fit md:max-h-[calc(100dvh-3rem)] md:w-180 md:max-w-[calc(100dvw-3rem)]";
const SURFACE =
  "overflow-hidden rounded-card border border-hair bg-ground p-0 text-ink shadow-[0_2px_6px_color-mix(in_srgb,var(--color-ink)_6%,transparent)] backdrop:bg-ink/45 open:flex open:flex-col";

type ModalProps = {
  open: boolean;
  // Called once the modal has closed, by its close control, Escape or the scrim.
  onClose: () => void;
  // The title, which takes focus on opening and after a removal.
  titleRef: React.RefObject<HTMLHeadingElement | null>;
  // The line a removal leaves under the title, or "".
  removed: string;
  children: React.ReactNode;
};

/**
 * ProjectsModal is the full list of projects over the Overview: the title and close control in a
 * row that stays put, the line a removal leaves, then `children` in a body that scrolls under them.
 * It opens when `open` turns true with focus on the title.
 */
export function ProjectsModal({ open, onClose, titleRef, removed, children }: ModalProps) {
  const dialogRef = useRef<HTMLDialogElement>(null);
  const titleId = useId();
  const [scrolled, setScrolled] = useState(false);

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
    // The content is a long list, so focus starts on the static title at its head (APG dialog).
    titleRef.current?.focus();
  }, [open, titleRef]);

  function close() {
    dialogRef.current?.close();
  }

  function handleClose() {
    whenShut(dialogRef.current, () => {
      setScrolled(false);
      onClose();
    });
  }

  // A press on the dialog element itself lands on its border or, outside its box, on the scrim.
  function handleClick(event: React.MouseEvent<HTMLDialogElement>) {
    if (event.target !== event.currentTarget) {
      return;
    }
    if (pressedScrim(event.currentTarget.getBoundingClientRect(), event.clientX, event.clientY)) {
      close();
    }
  }

  return (
    <dialog
      ref={dialogRef}
      aria-labelledby={titleId}
      onClose={handleClose}
      onClick={handleClick}
      className={`${SHEET} ${SURFACE}`}
    >
      {open && (
        <>
          {/* The title's capitals 44px under the top, the close control's 44px circle centred on
              them and padx from the right edge. Once the list scrolls beneath it, the row's foot
              draws a hairline (Apple's scroll edge); at the top there is none. */}
          <div
            className={`relative shrink-0 border-b px-padx pt-5 ${scrolled ? "border-hair" : "border-transparent"}`}
          >
            <h2
              ref={titleRef}
              id={titleId}
              tabIndex={-1}
              className={`mr-14 w-fit ${pageTitleClass}`}
            >
              Projects
            </h2>
            {/* In the dialog from the start, so a removal's line is announced when it appears. */}
            <div role="status">
              {removed !== "" && (
                <p className="mt-4.5 -mb-0.5 text-cap leading-4 text-ink2">{removed}</p>
              )}
            </div>
            <CloseButton onClick={close} className="absolute top-[14.4px] right-padx" />
          </div>
          <div
            className="min-h-0 flex-1 overflow-y-auto overscroll-contain px-4 pb-6"
            onScroll={(event) => setScrolled(scrolledUnder(event.currentTarget.scrollTop))}
          >
            {children}
          </div>
        </>
      )}
    </dialog>
  );
}
