import type { WaitingTicket } from "./project-list";
import type { ProjectView } from "./project-view";
import { type BlockerStarts, reasonOf } from "./project-waiting";

const HEADING = "font-mono text-label font-semibold text-ink2";

type DetailsProps = {
  id: string;
  view: ProjectView;
  // The Overview's row leaves the moved line out at every width, so it is shown here at every width.
  onOverview: boolean;
};

/**
 * ProjectDetails is what a project's Details control opens: the status lines its row leaves out, the
 * tickets in flight, those waiting on a blocker, and the queue. A snapshot that could not be read has
 * nothing to open.
 */
export function ProjectDetails({ id, view, onOverview }: DetailsProps) {
  const { readable: snapshot, waiting, clearBlockers, starts, lines } = view;
  if (snapshot === null) {
    return null;
  }
  const moved = onOverview && lines.some((line) => line.moved);
  const waits = waiting.length > 0;
  // One id column for both lists, as wide as the longest id, so their titles share an edge.
  const idWidth = waits
    ? {
        width: `${Math.max(...[...snapshot.in_flight, ...waiting].map((ticket) => ticket.id.length))}ch`,
      }
    : undefined;

  return (
    <div id={id} className="mt-4 border-t border-hair pt-3">
      <div className={`mb-3 text-cap text-ink2${moved ? "" : " @md:hidden"}`}>
        {lines
          .filter((line) => !line.keep)
          .map((line, i) => (
            <p key={i} className={moved && !line.moved ? "@md:hidden" : undefined}>
              {line.text}
            </p>
          ))}
      </div>
      <h4 className={HEADING}>IN FLIGHT NOW</h4>
      {snapshot.in_flight.length === 0 ? (
        <p className="mt-2 text-cap text-ink2">Nothing is running.</p>
      ) : (
        <ul className="mt-2 flex flex-col gap-2">
          {snapshot.in_flight.map((ticket) => (
            <li key={ticket.id} className="flex items-baseline gap-3 text-label">
              <span className="font-mono text-ink2" style={idWidth}>
                {ticket.id}
              </span>
              <span className="min-w-0 flex-1 break-words text-ink">{ticket.title}</span>
              <span className="text-cap text-ink2">{ticket.stage}</span>
            </li>
          ))}
        </ul>
      )}
      {waits && (
        <>
          <h4 className={`${HEADING} mt-4`}>WAITING ON A BLOCKER</h4>
          <ul className="mt-2 flex flex-col gap-3">
            {waiting.map((ticket) => (
              <li key={ticket.id} className="flex items-baseline gap-3 text-label">
                <span className="shrink-0 font-mono text-ink2" style={idWidth}>
                  {ticket.id}
                </span>
                <div className="min-w-0 flex-1 break-words">
                  <p className="text-ink">{ticket.title}</p>
                  <Reason ticket={ticket} clearBlockers={clearBlockers} starts={starts} />
                </div>
              </li>
            ))}
          </ul>
        </>
      )}
      <p className="mt-3 text-cap text-ink2">
        {waits
          ? `${snapshot.queued} queued`
          : `${snapshot.queued} queued, ${snapshot.queued_blocked} of them wait on a blocker`}
      </p>
    </div>
  );
}

type ReasonProps = { ticket: WaitingTicket; clearBlockers: boolean; starts: BlockerStarts };

// Reason is the blocker and what it is doing, or the step that is mine, told apart by words and
// weight rather than colour alone.
function Reason({ ticket, clearBlockers, starts }: ReasonProps) {
  const { mine, words } = reasonOf(ticket, clearBlockers, starts);
  return (
    <p className="text-cap leading-4 text-ink2">
      {mine ? (
        <>
          <span className="font-semibold text-ink">{`${ticket.blocker_id} needs you:`}</span>{" "}
          {words}
        </>
      ) : (
        `${ticket.blocker_id} ${words}`
      )}
    </p>
  );
}
