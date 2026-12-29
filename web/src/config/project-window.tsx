import { useBlocker } from "@tanstack/react-router";
import { useEffect, useId, useRef, useState } from "react";
import { ActionButton, ButtonPair } from "../action-button";
import { LOCK_SCROLL, closeOnScrim } from "../dialog-close";
import type { ScrimClick } from "../dialog-close";
import { syncModal } from "../projects-modal-state";
import {
  changesOf,
  saveProjectSettings,
  settingsWords,
  shownSwitches,
  withFlipped,
} from "./project-settings";
import type { Chosen, SettingsStatus } from "./project-settings";
import { FIELD_NAMES, PROJECT_FIELDS, noEffect } from "./project-switches";
import type { ProjectField, ProjectSwitches, SavedSwitches } from "./project-switches";
import { SwitchRow } from "./switch";

// What each setting does, a sentence to a line.
const SAYS: Record<ProjectField, readonly string[]> = {
  auto_merge: ["This project's own PRs merge themselves, while Auto-merge on Configuration is on."],
  front_end: ["On, they merge themselves like any other PR. Off, they wait for you to merge them."],
  clear_blockers: [
    "Also starts what a started ticket depends on, in any phase or none, and marks merged tickets Done once nothing is left to check by hand. Off, both are yours to do.",
    "An open blocker is never skipped, and the run and budget limits still apply.",
  ],
};
const NO_EFFECT = "No effect now: Auto-merge on Configuration is off.";

type WindowProps = {
  // The project with its saved values, which a re-read of the list may move while the window is open.
  project: ProjectSwitches;
  // The page's Auto-merge switch shows Off, so the project's own has no effect.
  mainOff: boolean;
  // Called once the window has closed, by its buttons, Escape or a press outside it.
  onClose: () => void;
  onAnswered: (repository: string, switches: SavedSwitches) => void;
  // Called after every save, made or not, with what it sent.
  onEnded: (changes: Chosen) => void;
};

/**
 * ProjectWindow is one project's settings over Configuration: its name and repository, each switch
 * with what it does, and its own BACK and SAVE. It is open while it is mounted. SAVE sends only what
 * changed and closes it; a failed save keeps it open with what was chosen. Nothing closes it while a
 * save is under way, the browser's Back included, so the owner sees how it ended.
 */
export function ProjectWindow({ project, mainOff, onClose, onAnswered, onEnded }: WindowProps) {
  const dialogRef = useRef<HTMLDialogElement>(null);
  // Set from the press to the reply, so a second press before the next draw sends nothing.
  const sendingRef = useRef(false);
  const [chosen, setChosen] = useState<Chosen>({});
  const [status, setStatus] = useState<SettingsStatus>("idle");
  const repositoryId = useId();
  const statusId = useId();

  useEffect(() => {
    const dialog = dialogRef.current;
    syncModal(dialog, true, () =>
      dialog?.querySelector<HTMLButtonElement>("button:not(:disabled)")?.focus(),
    );
  }, []);

  // enableBeforeUnload is off: a reload or a leave of the site is the browser's to make.
  useBlocker({ shouldBlockFn: () => sendingRef.current, enableBeforeUnload: false });

  const shown = shownSwitches(project, chosen);
  const changes = changesOf(project, chosen);
  const changed = Object.keys(changes).length > 0;
  const saving = status === "saving";
  const canSave = changed && !saving;
  const failed = status === "failed" && changed;

  function close() {
    dialogRef.current?.close();
  }

  function flip(field: ProjectField) {
    setStatus("idle");
    setChosen((was) => withFlipped(project, was, field));
  }

  function save() {
    if (!canSave || sendingRef.current) {
      return;
    }
    sendingRef.current = true;
    void saveProjectSettings(project.repository, changes, {
      setStatus,
      current: () => dialogRef.current?.open === true,
      close,
      answered: (switches) => onAnswered(project.repository, switches),
      ended: () => {
        sendingRef.current = false;
        onEnded(changes);
      },
    });
  }

  function handleClick(event: ScrimClick) {
    if (!saving) {
      closeOnScrim(event, close);
    }
  }

  // A browser without `closedby` still closes the dialog on Escape, so it is opened again.
  function handleClose() {
    if (sendingRef.current) {
      dialogRef.current?.showModal();
      return;
    }
    onClose();
  }

  return (
    <dialog
      ref={dialogRef}
      {...LOCK_SCROLL}
      aria-label={`${project.name} settings`}
      aria-describedby={repositoryId}
      closedby={saving ? "none" : "closerequest"}
      onClose={handleClose}
      onClick={handleClick}
      className="m-auto max-h-dvh w-full max-w-[min(28.75rem,calc(100dvw-2rem))] overflow-auto rounded-card border border-hair bg-card px-6.25 pt-7.25 pb-5.25 text-ink backdrop:bg-ink/45"
    >
      <h2 className="text-head leading-6 font-semibold wrap-break-word">{project.name}</h2>
      <p id={repositoryId} className="mt-2 text-label leading-5 font-semibold wrap-break-word">
        {project.repository}
      </p>
      <div className="mt-3.25 flex flex-col gap-2 border-t border-hair pt-2.25">
        {PROJECT_FIELDS.map((field) => (
          <div key={field}>
            <SwitchRow
              name={FIELD_NAMES[field]}
              level="h3"
              on={shown[field]}
              disabled={saving}
              onToggle={() => flip(field)}
            >
              <div className="-mt-1">
                {SAYS[field].map((sentence, i) => (
                  <p key={sentence} className={`leading-4.5 ${i === 0 ? "" : "mt-1 text-ink2"}`}>
                    {sentence}
                  </p>
                ))}
                {field === "auto_merge" && noEffect(shown, mainOff) && (
                  <p className="mt-1 leading-4.5 text-ink2">{NO_EFFECT}</p>
                )}
              </div>
            </SwitchRow>
          </div>
        ))}
      </div>
      {/* A failure is a new element, so a screen reader hears the alert arrive. */}
      <p
        key={failed ? "failed" : "status"}
        id={statusId}
        role={failed ? "alert" : "status"}
        className={`mt-2.5 text-label leading-4.5 ${failed ? "text-stop" : "text-ink2"}`}
      >
        {settingsWords(status, changed)}
      </p>
      <ButtonPair
        margin="mt-2.75"
        back={<ActionButton label="BACK" kind="secondary" disabled={saving} onClick={close} />}
        action={
          <ActionButton
            label="SAVE"
            kind="primary"
            aria-disabled={!canSave}
            aria-describedby={statusId}
            onClick={save}
          />
        }
      />
    </dialog>
  );
}
