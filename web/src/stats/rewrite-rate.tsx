import { guidelineOf } from "../autonomy/format";
import { isRewrite } from "../autonomy/guard";
import { captionClass } from "../caption";
import { PhaseModels, PhaseSlots } from "./phase-models";
import { isStatsAutonomy, REWRITE_NOT_READ, rewriteLine, type StatsAutonomy } from "./rewrite-line";
import { readFor, scopedUrl } from "./scoped-url";
import { useRead, type Read } from "./use-read";

const DEFINITION =
  "Rewrite rate is owner lines as a share of agent lines in merged PRs. Lower is better.";
const KEY =
  "Median PR is the middle PR's own rewrite rate. Pooled is the same rate over all of a model's lines.";

/**
 * RewriteRate is the Statistics card for the rewrite rate: what it measures, the figure over the
 * trailing window against the 20% guideline, the key to the figures under each model, and the
 * models of the three phases. A project chosen on the page narrows the rate and the models to its
 * own merged PRs; name is how the page names it.
 */
export function RewriteRate({ project, name }: { project: string | null; name: string | null }) {
  const url = scopedUrl("/api/autonomy", project);
  const read = useRead(url, isStatsAutonomy, "autonomyNotRead");
  return <RewriteRateView read={readFor(read, url)} name={name} project={project} />;
}

// RewriteRateView draws the card for the read it is given, for the project name names, or for every
// project.
export function RewriteRateView({
  read,
  name = null,
  project = null,
}: {
  read: Read<StatsAutonomy>;
  name?: string | null;
  project?: string | null;
}) {
  const view = read.status === "ready" ? read.body : null;
  const shown = view === null ? null : rewriteLine(view, name);
  const models = view !== null && shown !== null && shown.models;
  return (
    <section
      aria-labelledby="rewrite-rate-title"
      aria-busy={read.status === "loading"}
      className="card-frame py-4 max-sm:-mx-2.5"
    >
      <h2 id="rewrite-rate-title" className={`${captionClass} text-ink2`}>
        rewrite rate
      </h2>
      <p className="mt-1.5 text-cap text-ink2">{DEFINITION}</p>
      <div className="mt-1 min-h-4.5 text-label leading-4.5 text-ink2">
        {read.status === "loading" && <p role="status">Reading the rewrite rate…</p>}
        {read.status === "error" && <p role="alert">{REWRITE_NOT_READ}</p>}
        {shown !== null && <p>{shown.line}</p>}
      </div>
      {models && isRewrite(view.rewrite) && (
        <p className="mt-3.5 border-t border-hair pt-2 text-cap text-ink2">{KEY}</p>
      )}
      {read.status === "loading" && <PhaseSlots />}
      {/* A chosen project with no models keeps the loading card's slots, unseen, so the cards
          under this one never move up when its answer arrives. */}
      {shown !== null && !shown.models && (
        <div aria-hidden="true" className="invisible">
          <PhaseSlots />
        </div>
      )}
      {models && (
        <PhaseModels
          figures={view.rewrite}
          bar={guidelineOf(view.auto_merge.guideline)}
          project={project}
        />
      )}
    </section>
  );
}
