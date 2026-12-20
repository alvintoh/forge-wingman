import { captionClass } from "../caption";
import { summaryRows, type SummaryRow } from "./all-projects";
import { isNoTouch } from "./no-touch";
import { isStatsAutonomy } from "./rewrite-line";
import { isRunSuccess } from "./run-success";
import { useRead } from "./use-read";

/**
 * AllProjectsCard is the Statistics summary shown above a chosen project's cards: every project's run
 * success, no-touch merges and rewrite rate, each against what it is held to.
 */
export function AllProjectsCard() {
  const success = useRead("/api/run-success", isRunSuccess, "runSuccessNotRead");
  const touch = useRead("/api/no-touch", isNoTouch, "noTouchNotRead");
  const rewrite = useRead("/api/autonomy", isStatsAutonomy, "autonomyNotRead");
  return <AllProjectsCardView rows={summaryRows(success, touch, rewrite)} />;
}

/** AllProjectsCardView draws the rows, or holds their place while the reads are out. */
export function AllProjectsCardView({ rows }: { rows: SummaryRow[] | null }) {
  return (
    <section
      aria-labelledby="all-projects-title"
      aria-busy={rows === null}
      className="card-frame pt-6 pb-4 max-sm:-mx-2.5"
    >
      <h2 id="all-projects-title" className={`${captionClass} text-ink2`}>
        all projects
      </h2>
      {rows === null ? (
        <p role="status" className="mt-3 min-h-[8.5rem] text-label text-ink2">
          Reading every project's figures…
        </p>
      ) : (
        <dl className="mt-1">
          {rows.map((row, index) => (
            <div
              key={row.label}
              className={`flex items-baseline justify-between gap-4 py-2 ${index > 0 ? "border-t border-hair" : ""}`}
            >
              <dt className="text-body font-semibold text-ink">{row.label}</dt>
              <dd className="text-right">
                <span className="block font-mono text-title font-semibold text-ink">
                  {row.figure}
                </span>
                {row.against !== null && (
                  <span className="block text-cap text-ink2">{row.against}</span>
                )}
              </dd>
            </div>
          ))}
        </dl>
      )}
    </section>
  );
}
