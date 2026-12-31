import { useEffect, useId, useRef, useState } from "react";
import { hitAreaFocus, labelFocusRing, pillSetWidth } from "../button-style";
import { RemoveConfirm } from "../confirm-dialog";
import { LOCK_SCROLL } from "../dialog-close";
import { DisclosureRow } from "../disclosure-row";
import { attemptKey } from "../inbox/run";
import { SmallPill, TryAgainPill } from "../pill-button";
import { useProjectFilter } from "../project-filter";
import { displayName, type Project, type ProjectsState } from "../project-list";
import { sameRepository } from "../project-search";
import { RefreshButton, RefreshClock, RefreshNotice } from "../refresh-control";
import type { PageRefresh } from "../refresh-read";
import type { Read } from "../stats/use-read";
import type { GitHubMinutes } from "./minutes";
import { GitHubMinutesNote } from "./minutes-note";
import type { RunningRead } from "./read";
import {
  DEFER_FROM_PERCENT,
  type ColumnChars,
  type QueueCounts,
  type RemovalStanding,
  type RunningRun,
  barWords,
  columnChars,
  figureWords,
  minutesOf,
  overdueBy,
  percentOf,
  progressWords,
  queueWords,
  removedWords,
  stageRunLink,
  ticketLink,
  timeWords,
} from "./run";
import { useWrapped } from "./use-wrapped";

// The section lists this many runs before the row that opens the rest.
const SHOWN_RUNS = 3;

// What removing a build does, by whether the run already recorded how it ended.
const RUNNING_WORDS = "The build stops and its unsaved work is lost. Its ticket goes on hold.";
const ENDED_WORDS = "This build has already ended. Its ticket goes on hold.";

// countsOf sums the counts of the chosen project, or of every project. Held counts only where a
// stopped or stopping project holds its queue back; a running one's queue is about to move.
function countsOf(projects: ProjectsState, chosen: string | null): QueueCounts {
  const narrowed =
    chosen === null
      ? projects.projects
      : projects.projects.filter((project) => sameRepository(project.repository, chosen));
  let queued = 0;
  let held = 0;
  for (const project of narrowed) {
    if (project.paused) {
      held += project.queue.held;
    } else if (project.snapshot !== null && !project.snapshot.unreadable) {
      queued += project.snapshot.queued;
    }
  }
  return { queued, held };
}

// A link whose visible part is smaller than a target: its box is the visible control, and a 44px-tall
// area centred on it, as wide as the control or 44px, takes the tap. The ring is drawn round the
// visible part (labelFocusRing), never round that area.
const LINK_HIT = `${hitAreaFocus} relative inline-flex shrink-0 before:absolute before:top-1/2 before:left-1/2 before:h-11 before:w-full before:min-w-11 before:-translate-x-1/2 before:-translate-y-1/2`;

const CHIP =
  "inline-flex h-5.5 shrink-0 items-center rounded-full bg-accent px-2.5 font-mono text-micro font-semibold tracking-[1.2px] text-card";

// StageChip is the run's stage word on the accent pill. With an address for the stage's Actions run
// it opens that run in a new tab, marked by an up-right arrow after the word; without one it is the
// plain chip, which takes no focus.
function StageChip({ run }: { run: RunningRun }) {
  const address = stageRunLink(run);
  const word = run.stage.toUpperCase();
  if (address === null) {
    return <span className={CHIP}>{word}</span>;
  }
  return (
    <a
      href={address}
      target="_blank"
      rel="noopener noreferrer"
      aria-label={`Open the ${run.stage} run on GitHub`}
      className={LINK_HIT}
    >
      <span className={`${CHIP} ${labelFocusRing}`}>
        {word}
        <svg
          aria-hidden="true"
          width="8"
          height="8"
          viewBox="0 0 8 8"
          className="ml-1.25 shrink-0 overflow-visible"
        >
          <path
            d="M0 8L8 0M2.5 0H8V5.5"
            fill="none"
            stroke="currentColor"
            strokeWidth="1.5"
            strokeLinecap="round"
            strokeLinejoin="round"
          />
        </svg>
      </span>
    </a>
  );
}

const TICKET = "font-mono text-micro font-semibold tracking-[0.6px]";

// TicketId is the run's ticket id. With an address for its Linear issue it opens that issue in a new
// tab, in the accent and underlined; without one it is the plain id.
function TicketId({ run }: { run: RunningRun }) {
  const address = ticketLink(run);
  if (address === null) {
    return <span className={`shrink-0 ${TICKET} text-ink2`}>{run.ticket}</span>;
  }
  return (
    <a
      href={address}
      target="_blank"
      rel="noopener noreferrer"
      aria-label={`Open ${run.ticket} in Linear`}
      className={LINK_HIT}
    >
      <span className={`rounded-tag ${TICKET} text-accent underline ${labelFocusRing}`}>
        {run.ticket}
      </span>
    </a>
  );
}

// removalSpot marks where a row holds its removal: the bin, then "Removing…", then TRY AGAIN. The
// focus follows a removal from one to the next.
const SPOT_ATTR = "data-removal";
function removalSpot(run: RunningRun): Record<string, string> {
  return { [SPOT_ATTR]: attemptKey(run) };
}

// RemoveButton is the grey bin that asks to remove a run: 32px, with a 44px area centred on it, and
// taller than its line by the margin it takes back, so the row keeps its height.
function RemoveButton({ run, onRemove }: { run: RunningRun; onRemove: () => void }) {
  const name = `Remove ${run.ticket}`;
  return (
    <button
      type="button"
      aria-label={name}
      title={name}
      {...removalSpot(run)}
      onClick={onRemove}
      className={`${hitAreaFocus} relative -my-1.25 ml-auto inline-flex shrink-0 cursor-pointer before:absolute before:-inset-1.5`}
    >
      <span
        className={`grid size-8 place-items-center rounded-control border border-control-edge bg-control text-control-icon transition-colors duration-150 group-hover:bg-control-hover ${labelFocusRing}`}
      >
        <svg
          aria-hidden="true"
          width="16"
          height="16"
          viewBox="0 0 24 24"
          fill="none"
          stroke="currentColor"
          strokeWidth="2"
          strokeLinecap="round"
          strokeLinejoin="round"
        >
          <path d="M3 6h18M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6M8 6V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2M10 11v6M14 11v6" />
        </svg>
      </span>
    </button>
  );
}

const TRY_AGAIN = "TRY AGAIN";
const TRY_AGAIN_WIDTH = pillSetWidth([TRY_AGAIN]);

// NotRemoved says a run's removal did not go through, and asks again without a confirm.
function NotRemoved({ run, onRetry }: { run: RunningRun; onRetry: () => void }) {
  const name = `Try again to remove ${run.ticket}`;
  return (
    <div className="mt-2.5 flex items-center justify-between gap-x-3">
      <p role="alert" className="min-w-0 text-cap leading-4 text-stop">
        Not removed. The build could not be stopped.
      </p>
      {/* The pill's 44px area reaches past the 28px it draws; the row is as tall as the pill. */}
      <span className="-my-2 inline-flex shrink-0">
        <SmallPill
          label={TRY_AGAIN}
          kind="secondary"
          width={TRY_AGAIN_WIDTH}
          aria-label={name}
          title={name}
          {...removalSpot(run)}
          onClick={onRetry}
        />
      </span>
    </div>
  );
}

// What the list's rows need to remove a run.
type RowRemoval = {
  standingOf: (run: RunningRun) => RemovalStanding | undefined;
  // ask opens the confirm, and again sends the request without it.
  ask: (run: RunningRun) => void;
  again: (run: RunningRun) => void;
};

type RowProps = {
  run: RunningRun;
  // The instant the list was read, so every bar measures one clock.
  now: number;
  // Whether the row names its project: under All projects, not one chosen.
  named: boolean;
  projects: readonly Project[];
  // The card's widest figure and time, so every row sizes its columns alike.
  chars: ColumnChars;
  removal: RowRemoval;
};

// RunningRow is one run in flight: its stage, ticket and project over its title, then the bar of the
// time its stage has used, and under that bar the caption of its newest progress, whose age turns
// defer once the report is stale. The row itself goes nowhere: a run in flight has no PR, and the bar
// is time, never work done; only its stage chip and ticket id open elsewhere. A removal takes the
// caption's place, and the bin away, for as long as it stands.
function RunningRow({ run, now, named, projects, chars, removal }: RowProps) {
  const standing = removal.standingOf(run);
  const minutes = minutesOf(run.claimed_at, now);
  const limit = run.limit_minutes;
  const percent = percentOf(minutes, limit);
  const over = overdueBy(minutes, limit);
  const caption = progressWords(run.progress, now);
  const { ref: lineRef, wrapped } = useWrapped<HTMLDivElement>();
  return (
    <li className="border-t border-hair py-3 first:border-t-0">
      <div className="flex items-start gap-x-2.5">
        <div className="flex min-w-0 flex-wrap items-center gap-x-2.5 gap-y-1">
          <StageChip run={run} />
          <TicketId run={run} />
          {/* Past the line's room the project name takes a line of its own, and truncates there. */}
          {named && (
            <span className="max-w-full shrink-0 truncate font-mono text-micro tracking-[0.4px] text-muted">
              {displayName(run.repo, projects)}
            </span>
          )}
        </div>
        {standing === undefined && <RemoveButton run={run} onRemove={() => removal.ask(run)} />}
      </div>
      {/* 8px, not 4: a link's 44px area centred on the 22px chip ends 11px under it, and at 4px it
          reached 1.5px into the title's capitals; at 6px its tall lowercase letters still met it. */}
      <p className="mt-2 truncate text-body font-semibold text-ink">{run.title}</p>
      {/* The figure and time drop under the bar when the card's widest pair leaves it under 6rem. */}
      <div ref={lineRef} className="mt-2 flex flex-wrap items-baseline gap-x-3 gap-y-2">
        <div
          role="progressbar"
          aria-label={barWords(run.ticket, minutes, limit)}
          aria-valuemin={0}
          aria-valuemax={100}
          aria-valuenow={percent}
          className="h-1.5 min-w-0 shrink grow-10000 basis-24 overflow-hidden rounded-tag bg-track"
        >
          <div
            className={`h-full rounded-tag${percent > 0 ? " min-w-0.5" : ""} ${percent >= DEFER_FROM_PERCENT ? "bg-defer" : "bg-accent"}`}
            style={{ width: `${percent}%` }}
          />
        </div>
        <div className="flex min-w-0 grow flex-wrap justify-between gap-x-3 gap-y-1">
          <span
            className={`max-w-full font-mono text-label font-semibold ${wrapped ? "text-left" : "text-right"} ${over > 0 ? "text-defer" : "text-ink"}`}
            style={{ width: `${chars.figure}ch` }}
          >
            {figureWords(minutes, limit)}
          </span>
          <span
            className="ml-auto max-w-full text-right font-mono text-cap text-muted"
            style={{ width: `${chars.time}ch` }}
          >
            {timeWords(minutes, limit)}
          </span>
        </div>
      </div>
      {standing === "removing" && (
        <p
          role="status"
          tabIndex={-1}
          {...removalSpot(run)}
          className="mt-1 w-fit rounded-tag text-cap leading-4 font-semibold text-ink"
        >
          Removing…
        </p>
      )}
      {standing === "failed" && <NotRemoved run={run} onRetry={() => removal.again(run)} />}
      {/* One line, cut at the row's width; the tooltip carries the words the cut hides. */}
      {standing === undefined && (
        <p title={caption.full} className="mt-1 truncate text-cap leading-4 text-muted">
          {caption.lead}
          {caption.age !== "" && (
            <>
              {" · "}
              <span className={caption.stale ? "text-defer" : undefined}>{caption.age}</span>
            </>
          )}
        </p>
      )}
    </li>
  );
}

type ListProps = {
  // Every run in scope, so the columns are sized alike however many the list shows.
  runs: readonly RunningRun[];
  // How many of them the list draws.
  count: number;
  now: number;
  named: boolean;
  projects: readonly Project[];
  removal: RowRemoval;
};

// RunningList is the rows of the runs the card draws, their figure and time columns sized from
// every run in scope.
export function RunningList({ runs, count, now, named, projects, removal }: ListProps) {
  const chars = columnChars(runs, now);
  return (
    <ul>
      {runs.slice(0, count).map((run) => (
        <RunningRow
          key={`${run.repo} ${run.ticket} ${run.stage}`}
          run={run}
          now={now}
          named={named}
          projects={projects}
          chars={chars}
          removal={removal}
        />
      ))}
    </ul>
  );
}

// LoadingRows is the three skeleton rows the first read draws, shaped like the rows they stand in
// for: a stage chip, a ticket and a project over a title, a bar and the caption's slot.
function LoadingRows() {
  return (
    <div aria-hidden="true" className="card-frame mt-4 pb-1.25">
      {[0, 1, 2].map((row) => (
        <div key={row} className={`py-3 ${row === 0 ? "" : "border-t border-hair"}`}>
          <div className="flex items-center gap-2.5">
            <span className="h-5.5 w-17 shrink-0 rounded-full bg-track" />
            <span className="h-3 w-14 shrink-0 rounded-tag bg-track" />
            <span className="h-3 w-16 shrink-0 rounded-tag bg-track" />
          </div>
          <span className="mt-3 block h-3.5 w-3/4 rounded-tag bg-track" />
          <div className="mt-2.5 flex items-center gap-3">
            <span className="h-1.5 min-w-0 flex-1 rounded-tag bg-track" />
            {/* The drawn skeleton's figure and time columns, 31.2px and 72px. */}
            <span className="flex w-[31.2px] shrink-0 justify-end">
              <span className="h-3.5 w-7 rounded-tag bg-track" />
            </span>
            <span className="flex w-18 shrink-0 justify-end">
              <span className="h-3 w-14 rounded-tag bg-track" />
            </span>
          </div>
          {/* The caption slot every drawn row holds under its bar, so each row is as tall. */}
          <span className="mt-1 block h-4 w-40 rounded-tag bg-track" />
        </div>
      ))}
    </div>
  );
}

type SectionProps = {
  read: RunningRead;
  // The pause on private builds, noted with the runs.
  minutes: Read<GitHubMinutes>;
  // The Overview's project list: the rows' project names, and the queued line's counts.
  projects: ProjectsState;
  // The page's read control, drawn at the end of the heading row.
  refresh: PageRefresh;
  className: string;
};

/**
 * RunningSection is the Overview's RUNNING NOW section: the runs the dispatcher has claimed and not
 * settled, the longest running first, each with a bar of the time its stage has used against the run's
 * own limit and a caption of its newest progress under it. A project chosen in the filter narrows it
 * at once, and its rows drop the project name.
 */
export function RunningSection({ read, minutes, projects, refresh, className }: SectionProps) {
  const { state, retry, standingOf, remove } = read;
  const { project } = useProjectFilter();
  const headingId = useId();
  const [open, setOpen] = useState(false);
  const [confirming, setConfirming] = useState<{ run: RunningRun } | null>(null);
  const sectionRef = useRef<HTMLElement>(null);
  const headingRef = useRef<HTMLHeadingElement>(null);
  // The run whose removal the focus follows: its control goes as the removal starts, and its row as
  // it ends.
  const followed = useRef<RunningRun | null>(null);

  function send(run: RunningRun) {
    followed.current = run;
    void remove(run);
  }

  // The focus goes where its control went: to what the row shows of the removal now, then, with the
  // row gone, to the heading over what is left. It moves only when nothing else has it.
  useEffect(() => {
    if (followed.current === null) {
      return;
    }
    const spot = `[${SPOT_ATTR}="${CSS.escape(attemptKey(followed.current))}"]`;
    if (document.activeElement !== document.body) {
      if (!document.activeElement?.matches(spot)) {
        followed.current = null;
      }
      return;
    }
    const next = sectionRef.current?.querySelector<HTMLElement>(spot);
    (next ?? headingRef.current)?.focus({ preventScroll: true });
    if (!next) {
      followed.current = null;
    }
  }, [state.runs, standingOf]);

  const runs =
    state.status === "ready"
      ? state.runs.filter((run) => project === null || sameRepository(run.repo, project))
      : [];
  // The longest running first, whatever order the answer holds; a tie keeps the server's order.
  runs.sort((a, b) => Date.parse(a.claimed_at) - Date.parse(b.claimed_at));
  const folds = runs.length > SHOWN_RUNS;
  if (!folds && open) {
    setOpen(false);
  }

  const removed = state.removed.filter(
    (run) => project === null || sameRepository(run.repo, project),
  );
  const chosen = project === null ? null : displayName(project, projects.projects);
  const heading = ["running now", ...(chosen === null ? [] : [chosen])].join(", ");

  return (
    <section
      ref={sectionRef}
      aria-labelledby={headingId}
      aria-busy={state.status === "loading" ? true : undefined}
      className={`min-w-0 ${className}`}
    >
      <div>
        <div className="flex min-h-6.5 items-start gap-x-4">
          <h2
            ref={headingRef}
            id={headingId}
            tabIndex={-1}
            className="min-w-0 flex-1 py-[3.25px] font-mono text-label font-semibold text-ink2 uppercase wrap-break-word"
          >
            {heading}
          </h2>
          {refresh.readAt > 0 && (
            <span
              aria-busy={refresh.fetching ? true : undefined}
              className="flex shrink-0 items-center gap-1"
            >
              <RefreshClock refresh={refresh} />
              <RefreshButton refresh={refresh} />
            </span>
          )}
        </div>
        <RefreshNotice refresh={refresh} />
        {/* It stays mounted, so a run named in it is heard. */}
        <div role="status" className="text-cap leading-4 text-ink2">
          {removed.map((run) => (
            <p key={`${run.repo} ${run.ticket}`} className="mt-1.5 wrap-break-word">
              {removedWords(run)}
            </p>
          ))}
        </div>
      </div>
      {/* Everything under the heading and its notice, as one child. */}
      <div>
        {state.status === "loading" && <LoadingRows />}
        {state.status === "error" && (
          <div className="mt-4">
            <p role="alert" className="text-body">
              The runs in flight could not be read. Runs already started keep going.
            </p>
            <TryAgainPill onClick={retry} />
          </div>
        )}
        {state.status === "ready" && (
          <div className="card-frame mt-4 pb-1.25">
            <GitHubMinutesNote read={minutes} />
            {runs.length === 0 ? (
              <p className="flex min-h-13 items-center text-body">
                <span className="min-w-0 wrap-break-word">
                  {chosen === null ? "Nothing running" : `Nothing running for ${chosen}`}
                </span>
              </p>
            ) : (
              <RunningList
                runs={runs}
                count={folds && !open ? SHOWN_RUNS : runs.length}
                now={state.readAt}
                named={project === null}
                projects={projects.projects}
                removal={{ standingOf, ask: (run) => setConfirming({ run }), again: send }}
              />
            )}
            {folds && (
              <DisclosureRow
                open={open}
                label={`Show all ${runs.length} running`}
                onClick={() => setOpen((was) => !was)}
              />
            )}
          </div>
        )}
        {state.status === "loading" && (
          <p className="mt-2 hidden text-cap leading-4 text-muted @[51.25rem]:block">
            Reading the runs in flight…
          </p>
        )}
        {state.status === "ready" && projects.status === "ready" && (
          <p className="mt-2 hidden text-cap leading-4 text-muted @[51.25rem]:block">
            {queueWords(countsOf(projects, project))}
          </p>
        )}
      </div>
      {confirming !== null && (
        <RemoveConfirm
          opening={confirming}
          title="Remove this build?"
          who={`${displayName(confirming.run.repo, projects.projects)} · ${confirming.run.ticket}`}
          words={confirming.run.ended === true ? ENDED_WORDS : RUNNING_WORDS}
          onClose={() => setConfirming(null)}
          onConfirm={() => send(confirming.run)}
          marks={LOCK_SCROLL}
        />
      )}
    </section>
  );
}
