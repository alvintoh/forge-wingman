import { useLocation, useNavigate } from "@tanstack/react-router";
import { useCallback, useEffect, useId, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { ActionButton, ButtonPair } from "./action-button";
import { hitAreaFocus, labelFocusRing, pillSetWidth } from "./button-style";
import { describe, projectState, type StatePill } from "./project-view";
import { showModalOnBack } from "./show-modal-on-back";
import { AddProjectDialog } from "./add-project";
import { ProjectDetails } from "./project-details";
import { RemoveProjectDialog } from "./remove-project";
import { ProjectsModal } from "./projects-modal";
import {
  closeProjects,
  followAddress,
  type ModalPlace,
  noteRemoval,
  PROJECTS_PATH,
  returnFocus,
  shutModal,
} from "./projects-modal-state";
import { listedAfterRemoval, type Removal, settleRemoval } from "./remove-state";
import { AllProjectsRow, RadioChoice } from "./filter-radio";
import { useInbox } from "./inbox-context";
import { SmallPill, TryAgainPill } from "./pill-button";
import { postJSON } from "./post-json";
import { useKnownProject } from "./project-filter";
import { foldWithChosen } from "./project-fold";
import {
  displayName,
  type PhaseProgress,
  type Project,
  type ProjectsRead,
  type ProjectsState,
} from "./project-list";
import { usePageWide } from "./use-page-wide";

export const NO_PROJECT_LISTED = "No project is listed.";

// The section on the inbox shows this many projects, then a link to the rest.
const SECTION_PROJECTS = 3;

// Every small pill on the Projects card takes RESUME's width, the set's longest label.
const PROJECT_PILL_WIDTH = pillSetWidth(["STOP", "RESUME", "START", "ADD", "REMOVE"]);

// The Overview's card drops its radios narrower than the page's split, where the page's disclosure
// is the filter. They are hidden in CSS rather than left out, since only a container query knows
// the page's width at first paint. The card is a container itself, so these query the page's
// container by its name.
const PHONE_HIDDEN = "@max-[51.25rem]/page:hidden";
const RADIO_INDENT = "pl-8 @max-[51.25rem]/page:pl-0";

function plural(n: number, one: string, many: string): string {
  return `${n} ${n === 1 ? one : many}`;
}

// wholeIds keeps each ticket id in a sentence on one line, which a browser may split at its hyphen.
function wholeIds(words: string): React.ReactNode[] {
  return words.split(/([A-Z]+-\d+)/).map((part, i) =>
    i % 2 === 1 ? (
      <span key={i} className="whitespace-nowrap">
        {part}
      </span>
    ) : (
      part
    ),
  );
}

// The state chip's fill, as the design draws it: the word is in white on a solid pill.
const chipFill: Record<Exclude<StatePill, null>, string> = {
  CHECKING: "bg-muted",
  STOPPING: "bg-defer",
  STOPPED: "bg-muted",
  RUNNING: "bg-accent",
};

// ProjectStateChip is the project's state word on a solid pill, or nothing for an idle one.
export function ProjectStateChip({ project }: { project: Project }) {
  const pill = projectState(project);
  if (pill === null) {
    return null;
  }
  return (
    <span
      className={`inline-flex h-5.5 shrink-0 items-center rounded-full px-2.5 font-mono text-micro font-semibold tracking-[1.2px] text-card ${chipFill[pill]}`}
    >
      {pill}
    </span>
  );
}

function percent(phase: PhaseProgress): number {
  return phase.total > 0 ? Math.round((phase.done / phase.total) * 100) : 0;
}

// runsSentence and heldSentence word the stop confirm's counts, singular and plural.
function runsSentence(n: number): string {
  if (n === 0) {
    return "No run is in flight.";
  }
  return n === 1
    ? "The 1 run in flight finishes, and so does any ticket already planned."
    : `The ${n} runs in flight finish, and so does any ticket already planned.`;
}

function heldSentence(n: number): string {
  if (n === 0) {
    return "No ticket is queued.";
  }
  return n === 1
    ? "1 queued ticket stays delegated and waits until you resume."
    : `${n} queued tickets stay delegated and wait until you resume.`;
}

// The Overview's choice of one project to narrow the Actions to: the repository chosen as served, or
// null for all of them.
type ProjectFilter = {
  selected: string | null;
  onChoose: (repository: string | null) => void;
};

type EntryProps = {
  project: Project;
  // Every listed project, so a name two of them share keeps its owner.
  all: readonly Project[];
  now: number;
  refresh: () => void;
  // Makes the whole entry a radio of the filter.
  filter?: ProjectFilter;
  // Whether the list is a radio group: the filter's, on a page at least the split wide.
  grouped: boolean;
  // Offers REMOVE, which the Projects modal does and the Overview card does not; called once the project
  // is removed.
  onRemoved?: (repository: string, stillOpen: boolean) => void;
  // Draws the entry with its Details open at first.
  defaultOpen?: boolean;
};

// useFocusKept gives focus to `keeperRef`'s element when a button that had it goes with `offered`,
// so a read that takes the button away does not drop the keyboard to the top of the page.
function useFocusKept(offered: boolean) {
  const keeperRef = useRef<HTMLHeadingElement>(null);
  const lost = useRef(false);
  // The cleanup runs while the button is still in the page, so it can tell whether it had focus.
  const buttonRef = useCallback((button: HTMLButtonElement) => {
    return () => {
      lost.current = document.activeElement === button;
    };
  }, []);
  useEffect(() => {
    if (offered || !lost.current) {
      return;
    }
    lost.current = false;
    if (keeperRef.current !== null) {
      keeperRef.current.tabIndex = -1;
      keeperRef.current.focus();
    }
  }, [offered]);
  return { buttonRef, keeperRef };
}

/** ProjectEntry is one project's section on the Projects card and in the Projects window. */
export function ProjectEntry({
  project,
  all,
  now,
  refresh,
  filter,
  grouped,
  onRemoved,
  defaultOpen = false,
}: EntryProps) {
  const view = describe(project, now, {
    doneLine: onRemoved !== undefined,
    name: displayName(project.repository, all),
  });
  const { readable, phase } = view;
  const detailId = useId();
  const nameId = useId();
  const noticeId = useId();
  const dialogRef = useRef<HTMLDialogElement>(null);
  const stopRef = useRef<HTMLDialogElement>(null);
  const startBackRef = useRef<HTMLButtonElement>(null);
  const stopBackRef = useRef<HTMLButtonElement>(null);
  const [open, setOpen] = useState(defaultOpen);
  const { buttonRef, keeperRef } = useFocusKept(view.hasDetails);
  const [saving, setSaving] = useState(false);
  const [saveError, setSaveError] = useState(false);
  const [moved, setMoved] = useState<string | null>(null);
  const [stopError, setStopError] = useState(false);
  const [resumeError, setResumeError] = useState(false);
  const [removing, setRemoving] = useState(false);

  // start posts the phase this card showed; the server checks it is still the
  // current one, and a refusal leaves the list as it was.
  async function start() {
    if (readable === null) {
      return;
    }
    setSaving(true);
    setSaveError(false);
    setMoved(null);
    try {
      const response = await postJSON("/api/projects/start", {
        repository: project.repository,
        phase: readable.current,
      });
      if (response.status === 409) {
        setMoved(await response.text());
      } else if (!response.ok) {
        throw new Error(`the start endpoint answered ${response.status}`);
      }
      dialogRef.current?.close();
      refresh();
    } catch (err: unknown) {
      console.error("projectStartNotRequested", err);
      setSaveError(true);
    } finally {
      setSaving(false);
    }
  }

  // pause stops or resumes the project; a failure leaves the state as it was.
  async function pause(action: "stop" | "resume") {
    setSaving(true);
    setStopError(false);
    setResumeError(false);
    try {
      const response = await postJSON(`/api/projects/${action}`, {
        repository: project.repository,
      });
      if (!response.ok) {
        throw new Error(`the ${action} endpoint answered ${response.status}`);
      }
      stopRef.current?.close();
      refresh();
    } catch (err: unknown) {
      console.error("projectPauseNotSet", action, err);
      (action === "stop" ? setStopError : setResumeError)(true);
    } finally {
      setSaving(false);
    }
  }

  const eligible = readable?.eligible.length ?? 0;
  const blocked = readable?.eligible_blocked ?? 0;

  const control =
    view.button === "START" ? (
      <SmallPill
        kind="secondary"
        width={PROJECT_PILL_WIDTH}
        label="START"
        disabled={view.startDisabled}
        aria-describedby={view.startDisabled ? noticeId : undefined}
        aria-label={`Start ${readable?.current ?? "the phase"} in ${project.repository}`}
        onClick={() => {
          setSaveError(false);
          showModalOnBack(dialogRef.current, startBackRef.current);
        }}
      />
    ) : view.button === "STOP" ? (
      <SmallPill
        kind="secondary"
        width={PROJECT_PILL_WIDTH}
        label="STOP"
        aria-label={`Stop ${readable?.current ?? "the phase"} in ${project.repository}`}
        onClick={() => {
          setStopError(false);
          showModalOnBack(stopRef.current, stopBackRef.current);
        }}
      />
    ) : (
      view.button === "RESUME" && (
        <SmallPill
          kind="secondary"
          width={PROJECT_PILL_WIDTH}
          label="RESUME"
          disabled={saving}
          aria-label={`Resume ${readable?.current ?? "the phase"} in ${project.repository}`}
          onClick={() => pause("resume")}
        />
      )
    );

  // On the Overview the in flight line the waiting line replaced is in Details alone; the Projects
  // modal shows it too where it is wide.
  const shown = onRemoved ? view.lines : view.lines.filter((l) => !l.moved);
  const statusLines = (
    <div className={`${onRemoved ? "" : "mt-1.5 "}text-cap leading-4 text-ink2`}>
      {shown.map((l, i) => (
        <p
          key={i}
          className={`${l.keep ? "" : "hidden @md:block"} ${i === shown.length - 1 ? "@md:text-muted" : ""}`}
        >
          {l.parts ? (
            // Under the width where the line and REMOVE fit side by side, the line breaks at its
            // semicolon: progress, then activity.
            <>
              {l.parts[0]}
              <span className="hidden @min-[18.5rem]:inline">; </span>
              <br className="@min-[18.5rem]:hidden" />
              {l.parts[1]}
            </>
          ) : (
            l.text
          )}
        </p>
      ))}
    </div>
  );
  // Details opens the tickets that run or wait, and on a compact card the status lines it leaves out
  // (owner, 2026-10-22).
  const details = view.hasDetails && (
    <button
      ref={buttonRef}
      type="button"
      aria-expanded={open}
      aria-controls={detailId}
      aria-label={`${open ? "Hide details" : "Details"}: what is running${view.waiting.length > 0 ? " and what waits" : ""} in ${project.repository}`}
      className={`${hitAreaFocus} relative -mb-3.5 -ml-1 -mt-1.5 flex w-fit min-h-11 min-w-11 cursor-pointer items-center px-1 text-label leading-4 text-accent`}
      onClick={() => setOpen((v) => !v)}
    >
      <span className={`rounded-tag ${labelFocusRing}`}>{open ? "Hide details" : "Details"}</span>
    </button>
  );

  // Details goes with its button, so what is open can always be shut.
  const opened = open && view.hasDetails;

  // Everything a section draws under its status lines and Details control. The modal shares the
  // REMOVE cell's row with it, so the last line of any of it is what the pill centres on and the
  // rule under the section stays below the pill.
  const below = (
    <>
      {project.snapshot?.unreadable && (
        <div className="mt-3 flex items-center justify-between gap-4">
          <p role="status" className="text-cap text-ink2">
            The phases could not be read at {new Date(project.snapshot.at).toLocaleTimeString()}.
          </p>
          <span className={`relative flex${onRemoved ? " -my-3.5" : ""}`}>
            <TryAgainPill onClick={refresh} />
          </span>
        </div>
      )}
      {view.notice !== null && (
        <p id={noticeId} className="mt-0.5 text-cap leading-4 wrap-break-word text-muted">
          {view.notice}
        </p>
      )}
      {resumeError && (
        <p role="alert" className="mt-3 text-cap text-stop">
          The resume was not made. Nothing changed; try again.
        </p>
      )}
      {moved !== null && (
        <p role="alert" className="mt-3 text-cap text-defer">
          The start was not requested: {moved}.
        </p>
      )}

      {opened && <ProjectDetails id={detailId} view={view} onOverview={onRemoved === undefined} />}
    </>
  );

  // With what waits listed, only the short queue line at the foot shares its row with REMOVE, so the
  // lists take the whole width: beside the pill's column a phone leaves a step a word a line.
  const overlaid = opened && view.waiting.length > 0;

  const pad = onRemoved ? "pb-[22px]" : "pb-4";

  return (
    // One project is one section of the Projects card. Its vertical rhythm is the drawing's,
    // measured from the section's top (the card's edge, or the rule above it): the pill at 22.8 and
    // the name's baseline at 42, the phase row's at 74, the bar at 84, the first status line's at
    // 108 and 16 apart, Details 24 under the last line, and the next rule (or the card's edge) 20
    // under the last baseline. Each margin below is that gap less the 16px line box around the
    // baseline (its baseline sits 12px down). pt: 22.8, less the 8px between the 44px hit area and
    // the 28px pill, less the 1px rule or card edge. A 16px line box leaves 4px under its baseline,
    // so the rule 20 under the baseline is pb-4 (16px) under the box; the modal's REMOVE sections
    // put it 22px under the box (26 under the baseline), so the 28px pill centred on the box ends
    // 6px below it and 16px above the rule. Beside the Overview's 32px gutter, a card whose content
    // box is under 17rem (272px), about 326px of card with its 26px padding and 1px border a side,
    // leaves the name under 8 characters between the chip and the pill, so the pill takes a line
    // of its own.
    <li
      role={grouped ? "none" : undefined}
      className={`border-t border-hair pt-[13.8px] ${pad} first:border-t-0 ${filter ? `relative ${RADIO_INDENT} nth-2:border-t-0` : ""}`}
    >
      {filter && (
        <span className={`contents ${PHONE_HIDDEN}`}>
          <RadioChoice
            labelledBy={nameId}
            checked={project.repository === filter.selected}
            onChoose={() => filter.onChoose(project.repository)}
            bulletClass="top-[25.8px]"
          >
            {/* The name's tooltip, in the radio over it: on the radio it would be read twice. */}
            <span
              aria-hidden="true"
              title={project.repository}
              className="absolute top-[13.8px] right-padx left-[calc(var(--spacing-padx)+2rem)] h-11"
            />
          </RadioChoice>
        </span>
      )}
      <div className="min-w-0">
        <div className="min-w-0">
          <div className="flex min-h-11 flex-wrap items-center justify-between gap-x-3 @min-[17rem]:flex-nowrap">
            {/* The name takes the room and every row keeps the control's slot, so each chip ends
                12px left of the slot, on one edge with the others. */}
            <div className="flex min-h-11 min-w-0 grow items-center gap-2.5">
              <h3
                ref={keeperRef}
                id={nameId}
                title={project.repository}
                aria-label={project.repository}
                className="mr-auto min-w-0 truncate text-body leading-5 font-semibold text-ink"
              >
                {displayName(project.repository, all)}
              </h3>
              <ProjectStateChip project={project} />
            </div>
            <span
              style={PROJECT_PILL_WIDTH}
              className={`relative ml-auto shrink-0 justify-end font-mono text-micro ${control ? "flex" : "hidden @min-[17rem]:flex"}`}
            >
              {control}
            </span>
          </div>
          {readable !== null && phase !== null && (
            <div className="mt-[3.2px] flex items-baseline justify-between gap-4 text-label leading-4 font-semibold text-ink">
              <span className="break-words">{phase.name}</span>
              <span className="font-mono">{percent(phase)}%</span>
            </div>
          )}
          {phase !== null && (
            <div
              role="progressbar"
              aria-label={`${phase.name} in ${project.repository}`}
              aria-valuemin={0}
              aria-valuemax={100}
              aria-valuenow={percent(phase)}
              className="mt-1.5 h-1.5 overflow-hidden rounded-tag bg-track"
            >
              <div
                className="h-full rounded-tag bg-accent"
                style={{ width: `${percent(phase)}%` }}
              />
            </div>
          )}
          {onRemoved ? (
            // REMOVE sits at the right of the section's last line of text, 12px clear of every line,
            // its pill centred on that line (a 16px line box, the cell it sits in). Everything
            // under the status lines shares the left cell, so the last line shown is the row's
            // bottom and the rule stays its padding below it. With no phase row the first line's
            // baseline is 24 under the name's (42 to 66): its 16px box starts at 54, 3.8 above the
            // 57.8 where the name's 44px row ends.
            <div
              className={`${phase === null ? "-mt-[3.8px]" : "mt-1.5"} grid grid-cols-[minmax(0,1fr)_auto] gap-x-3`}
            >
              <div className={overlaid ? "col-span-2 col-start-1 row-start-1 min-w-0" : "min-w-0"}>
                {statusLines}
                {details}
                {below}
              </div>
              <span
                style={PROJECT_PILL_WIDTH}
                className={`relative h-4 self-end font-mono text-micro${overlaid ? " col-start-2 row-start-1" : ""}`}
              >
                <span className="absolute top-1/2 right-0 flex -translate-y-1/2">
                  <SmallPill
                    kind="secondary"
                    width={PROJECT_PILL_WIDTH}
                    label="REMOVE"
                    aria-label={`Remove ${project.repository}`}
                    aria-haspopup="dialog"
                    onClick={() => setRemoving(true)}
                  />
                </span>
              </span>
            </div>
          ) : (
            <>
              {statusLines}
              {details}
            </>
          )}
        </div>
      </div>

      {!onRemoved && below}

      {onRemoved && (
        <RemoveProjectDialog
          open={removing}
          project={project}
          onClose={() => setRemoving(false)}
          onRemoved={(stillOpen) => onRemoved(project.repository, stillOpen)}
        />
      )}
      {/* Both dialogs sit in the body, so the card moving between columns never takes an open
          modal with it. */}
      {createPortal(
        <dialog
          ref={stopRef}
          aria-labelledby={`${detailId}-stop-title`}
          className="m-auto max-h-dvh w-full max-w-[min(var(--container-phone),calc(100dvw-2rem))] overflow-auto rounded-card border border-hair bg-card p-6 text-ink backdrop:bg-ink/40"
        >
          <h2 id={`${detailId}-stop-title`} className="text-head font-semibold">
            Stop {readable?.current ?? "the phase"} in {project.repository}?
          </h2>
          <p className="mt-3 text-body text-ink2">
            No new tickets start. {runsSentence(project.queue.in_flight)}{" "}
            {heldSentence(project.queue.held)}
          </p>
          {stopError && (
            <p role="alert" className="mt-3 text-body text-stop">
              The stop was not made. Nothing changed; try again.
            </p>
          )}
          <ButtonPair
            back={
              <ActionButton
                ref={stopBackRef}
                kind="secondary"
                label="BACK"
                onClick={() => stopRef.current?.close()}
              />
            }
            action={
              <ActionButton
                kind="primary"
                label="STOP PHASE"
                disabled={saving}
                onClick={() => pause("stop")}
              />
            }
          />
        </dialog>,
        document.body,
      )}

      {readable !== null &&
        createPortal(
          <dialog
            ref={dialogRef}
            aria-labelledby={`${detailId}-title`}
            className="m-auto max-h-dvh w-full max-w-[min(var(--container-phone),calc(100dvw-2rem))] overflow-auto rounded-card border border-hair bg-card p-6 text-ink backdrop:bg-ink/40"
          >
            <h2 id={`${detailId}-title`} className="text-head font-semibold">
              Start {readable.current} in {project.repository}?
            </h2>
            <p className="mt-3 text-body text-ink2">
              Delegates {plural(eligible, "ticket", "tickets")} to the runner. {blocked} wait on a
              blocker; the rest start as the run limits allow.
            </p>
            {view.alsoStarts !== null && (
              <p className="mt-2 text-body text-ink2">{wholeIds(view.alsoStarts)}</p>
            )}
            {saveError && (
              <p role="alert" className="mt-3 text-body text-stop">
                The start was not requested. Nothing changed; try again.
              </p>
            )}
            <ButtonPair
              back={
                <ActionButton
                  ref={startBackRef}
                  kind="secondary"
                  label="BACK"
                  onClick={() => dialogRef.current?.close()}
                />
              }
              action={
                <ActionButton kind="primary" label="START" disabled={saving} onClick={start} />
              }
            />
          </dialog>,
          document.body,
        )}
    </li>
  );
}

type CardProps = {
  projects: Project[];
  // Every listed project; `projects` may be only the ones the card shows.
  all: readonly Project[];
  total: number;
  now: number;
  stale: boolean;
  // Offers the full list, which the modal of every project does not: See all calls it.
  onSeeAll?: () => void;
  // The See all control, which takes focus back when the full list closes.
  seeAllRef?: React.Ref<HTMLButtonElement>;
  refresh: () => void;
  // Lists the projects as the radios of a filter, after one for all of them.
  filter?: ProjectFilter;
  // Offers REMOVE on every project.
  onRemoved?: (repository: string, stillOpen: boolean) => void;
  // Starts at its container's top, as the modal's list does under its title row, rather than 16px
  // under a caption.
  flush?: boolean;
};

// ProjectsCard is ONE elevated card: each project a section split from the next by a rule, then
// the footer row with SEE ALL at the left and the ADD pill at the right. With no project listed
// the card is the footer alone.
function ProjectsCard({
  projects,
  all,
  total,
  now,
  stale,
  onSeeAll,
  seeAllRef,
  refresh,
  filter,
  onRemoved,
  flush = false,
}: CardProps) {
  const [adding, setAdding] = useState(false);
  const addRef = useRef<HTMLButtonElement>(null);
  // Narrower than the split the radios are hidden and the page's disclosure filters, so the list
  // drops its radio group role with them.
  const { ref: cardRef, wide } = usePageWide<HTMLDivElement>();
  const grouped = filter !== undefined && wide;
  return (
    <>
      {stale && (
        <p role="status" className={`${flush ? "" : "mt-4 "}text-cap text-defer`}>
          The list could not be refreshed; showing the last read.
        </p>
      )}
      {/* The card is compact while its content is narrower than 28rem: on a phone and in the
          Overview's sidebar at every width. A wider card, in the desktop Projects modal or the
          stacked Overview of a tablet, keeps its full rows. */}
      <div ref={cardRef} className={`card-frame @container ${flush && !stale ? "" : "mt-4"}`}>
        {projects.length > 0 && (
          <ul
            role={grouped ? "radiogroup" : undefined}
            aria-label={grouped ? "Project filter" : undefined}
          >
            {filter && (
              <li
                role={grouped ? "none" : undefined}
                className={`border-b border-hair ${PHONE_HIDDEN}`}
              >
                <AllProjectsRow
                  checked={filter.selected === null}
                  onChoose={() => filter.onChoose(null)}
                />
              </li>
            )}
            {projects.map((project) => (
              <ProjectEntry
                key={project.repository}
                project={project}
                all={all}
                now={now}
                refresh={refresh}
                filter={filter}
                grouped={grouped}
                onRemoved={onRemoved}
              />
            ))}
          </ul>
        )}
        {/* The footer's rule and its 52px row, then 6px to the card's edge (less its 1px border). */}
        <div className={`pb-1.25 ${projects.length > 0 ? "border-t border-hair" : ""}`}>
          <div className="flex min-h-13 items-center justify-between gap-4">
            {projects.length === 0 ? (
              <p className="text-body">{NO_PROJECT_LISTED}</p>
            ) : onSeeAll ? (
              <button
                ref={seeAllRef}
                type="button"
                aria-haspopup="dialog"
                onClick={onSeeAll}
                className={`${hitAreaFocus} inline-flex min-h-13 min-w-11 cursor-pointer items-center text-label font-semibold text-ink`}
              >
                <span
                  className={`inline-flex items-center gap-[9.5px] rounded-tag ${labelFocusRing}`}
                >
                  See all {total} {total === 1 ? "project" : "projects"}
                  <svg
                    aria-hidden="true"
                    width="5"
                    height="10"
                    viewBox="0 0 5 10"
                    className="overflow-visible text-ink2"
                  >
                    <path
                      d="M0 0l5 5l-5 5"
                      fill="none"
                      stroke="currentColor"
                      strokeWidth="1.75"
                      strokeLinecap="round"
                      strokeLinejoin="round"
                    />
                  </svg>
                </span>
              </button>
            ) : (
              <span />
            )}
            <SmallPill
              kind="secondary"
              width={PROJECT_PILL_WIDTH}
              ref={addRef}
              label="ADD"
              aria-label="Add a project"
              onClick={() => setAdding(true)}
            />
          </div>
        </div>
      </div>
      <AddProjectDialog
        open={adding}
        onClose={() => {
          setAdding(false);
          addRef.current?.focus();
        }}
        onAdded={refresh}
      />
    </>
  );
}

type PanelsProps = {
  state: ProjectsState;
  retry: () => void;
  // The margin above a panel; the default is the gap under a caption.
  className?: string;
  children: React.ReactNode;
};

// The loading and error panels both views share.
export function ProjectsPanels({ state, retry, className = "mt-4", children }: PanelsProps) {
  if (state.status === "loading") {
    return (
      <p role="status" className={`${className} text-body`}>
        Reading the projects…
      </p>
    );
  }
  if (state.status === "error") {
    return (
      <div className={className}>
        <p role="alert" className="text-body">
          The projects could not be read.
        </p>
        <TryAgainPill onClick={retry} />
      </div>
    );
  }
  return children;
}

type HeadingProps = {
  id: string;
  className?: string;
  // Makes the caption a focus target, which the Projects modal returns to when See all is gone.
  headingRef?: React.Ref<HTMLHeadingElement>;
};

// ProjectsHeading is the PROJECTS caption over the Overview's card and the filter column.
export function ProjectsHeading({ id, className = "", headingRef }: HeadingProps) {
  return (
    <div className={`flex min-h-6.5 items-start ${className}`}>
      <h2
        ref={headingRef}
        id={id}
        tabIndex={headingRef === undefined ? undefined : -1}
        className="py-[3.25px] font-mono text-label font-semibold text-ink2"
      >
        PROJECTS
      </h2>
    </div>
  );
}

type ProjectsSectionProps = {
  className: string;
  read: ProjectsRead;
  // The Overview's title, where focus goes when the modal closes before the section is drawn.
  pageTitleRef?: React.RefObject<HTMLHeadingElement | null>;
};

// ProjectsSection is the inbox's PROJECTS section: the newest three, then See all, as the radios that
// narrow the Actions to one project, with a chosen project past the three listed after them.
// Narrower than the split the card has no radios: the page's disclosure is the filter there.
// See all opens the full list, each project with REMOVE, as a modal over the Overview; the /projects
// address opens the Overview with it open. The section waits for the inbox's first read, settled or
// failed, so the Actions list does not push it down when it arrives; the modal does not wait.
export function ProjectsSection({ className, read, pageTitleRef }: ProjectsSectionProps) {
  const { state, refresh, retry } = read;
  const { state: inbox } = useInbox();
  const [released, setReleased] = useState(inbox.status !== "loading");
  if (!released && inbox.status !== "loading") {
    setReleased(true);
  }

  const atProjects = useLocation({ select: (location) => location.pathname === PROJECTS_PATH });
  const navigate = useNavigate();
  const [place, setPlace] = useState<ModalPlace>({ open: atProjects, atProjects, removed: "" });
  const followed = followAddress(place, atProjects);
  if (followed !== place) {
    setPlace(followed);
  }
  const seeAllRef = useRef<HTMLButtonElement>(null);
  const headingRef = useRef<HTMLHeadingElement>(null);
  const titleRef = useRef<HTMLHeadingElement>(null);

  // The read on screen when a removal lands, which may be newer than the one its confirm opened on.
  const latest = useRef(state);
  useEffect(() => {
    latest.current = state;
  });
  const [removal, setRemoval] = useState<Removal | null>(null);
  // The Overview's card and the modal both leave a removed project out until a read does.
  const listed = listedAfterRemoval(state, removal);
  const { known, choose } = useKnownProject(listed.projects, state.status === "ready");

  function handleRemoved(repository: string, stillOpen: boolean) {
    const settled = settleRemoval(repository, latest.current, stillOpen);
    setRemoval(settled.removal);
    setPlace((p) => noteRemoval(p, settled.words));
    if (settled.focusHeading) {
      titleRef.current?.focus();
    }
    refresh();
  }

  function handleClose() {
    closeProjects(atProjects, {
      shut: () => setPlace(shutModal),
      leave: () => {
        void navigate({ to: "/", search: true, replace: true, resetScroll: false });
      },
      refocus: () =>
        returnFocus([seeAllRef.current, headingRef.current, pageTitleRef?.current ?? null]),
    });
  }

  return (
    <>
      <ProjectsModal
        open={followed.open}
        onClose={handleClose}
        titleRef={titleRef}
        removed={followed.removed}
      >
        <ProjectsPanels state={state} retry={retry} className="">
          <ProjectsCard
            projects={listed.projects}
            all={listed.projects}
            total={listed.total}
            now={state.readAt}
            stale={state.stale}
            refresh={refresh}
            onRemoved={handleRemoved}
            flush
          />
        </ProjectsPanels>
      </ProjectsModal>
      {released && (
        <section aria-labelledby="projects-heading" className={`min-w-0 ${className}`}>
          <ProjectsHeading id="projects-heading" headingRef={headingRef} />
          <div className="@[51.25rem]:row-span-2">
            <ProjectsPanels state={state} retry={retry}>
              <ProjectsCard
                projects={foldWithChosen(listed.projects, SECTION_PROJECTS, known)}
                all={listed.projects}
                total={listed.total}
                now={state.readAt}
                // The Overview's refresh notice says a failed re-read, so the card does not say it again here.
                stale={false}
                onSeeAll={() => setPlace((p) => ({ ...p, open: true }))}
                seeAllRef={seeAllRef}
                refresh={refresh}
                filter={{ selected: known?.repository ?? null, onChoose: choose }}
              />
            </ProjectsPanels>
          </div>
        </section>
      )}
    </>
  );
}
