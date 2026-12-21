import { Link } from "@tanstack/react-router";
import { useEffect } from "react";
import {
  UNKNOWN_MODEL,
  modelName,
  isRed,
  phaseWord,
  prsWord,
  servedRate,
  spreadText,
  tooFewForSpread,
  whole,
} from "../autonomy/format";
import { isRewrite } from "../autonomy/guard";
import { PHASES } from "../autonomy/types";
import type { ModelRow, Phase } from "../autonomy/types";
import { hitAreaFocus, labelFocusRing } from "../button-style";
import { captionClass } from "../caption";

// The rate at which a model's median bar is full.
const MEDIAN_CAP = 0.3;

// The models a phase lists: the most used first, the rest behind a link to Autonomy.
const TOP_MODELS = 3;

type RowProps = { phase: Phase; row: ModelRow; bar: number };

// A model's figure colour: the defer colour above the guideline, the accent within it, and the
// muted ink for a model with no median to colour.
function toneOf(row: ModelRow, above: boolean): string {
  if (above) {
    return "text-defer";
  }
  return row.median_value === null ? "text-ink2" : "text-accent";
}

// The words that say a median is over the guideline, so colour never carries it alone.
function AboveWords({ bar, className }: { bar: number; className: string }) {
  return <span className={className}>{`above ${whole(bar)}`}</span>;
}

// The most used model of a phase: its name, its median PR rewrite rate large on the right, the
// pooled rate and PR count beneath with "above 20%" at the right when the median is over, and a
// bar for the median on a 0 to 30% axis. A model with a rate and under ten PRs has no right-hand
// figure: the count beneath is the only place it prints.
function LeadModel({ phase, row, bar }: RowProps) {
  const above = isRed(row.median_value, bar);
  const counted = tooFewForSpread(row);
  const tone = toneOf(row, above);
  return (
    <li className="mt-3 mb-1">
      <div className="flex items-baseline justify-between gap-3">
        <p className="min-w-0 text-label leading-4 font-semibold wrap-break-word">
          {phaseWord(phase, row.model)}
        </p>
        {!counted && (
          <p
            className={`shrink-0 font-mono font-semibold ${row.median === null ? "text-label" : "text-title"} ${tone}`}
          >
            {spreadText(row.median, row)}
          </p>
        )}
      </div>
      <div className="mt-0.5 flex justify-between gap-3 text-micro leading-4">
        <p className="min-w-0 text-muted">
          {`pooled ${servedRate(row.rate, row.rate_value, "no rate")}, ${prsWord(row.prs)}`}
        </p>
        {above && <AboveWords bar={bar} className="shrink-0 text-right font-semibold text-ink2" />}
      </div>
      {row.median_value !== null && (
        <div aria-hidden="true" className="mt-1.5 h-1.5 min-w-0.5 rounded-full bg-track">
          <div
            className={`h-full min-w-0.5 rounded-full ${above ? "bg-defer" : "bg-accent"}`}
            style={{ width: `${Math.min(row.median_value / MEDIAN_CAP, 1) * 100}%` }}
          />
        </div>
      )}
    </li>
  );
}

// The second and third most used models: one line, the name on the left and the median on the
// right, with "above 20%" beside it when over. A model under ten PRs prints its PR count there.
function CompactModel({ phase, row, bar }: RowProps) {
  const above = isRed(row.median_value, bar);
  return (
    <li className="mt-2 flex items-baseline justify-between gap-3">
      <p className="min-w-0 text-label leading-4 font-semibold wrap-break-word">
        {phaseWord(phase, row.model)}
      </p>
      <p className="flex shrink-0 items-baseline gap-2">
        {above && <AboveWords bar={bar} className="text-micro font-semibold text-ink2" />}
        <span className={`font-mono text-label font-semibold ${toneOf(row, above)}`}>
          {spreadText(row.median, row)}
        </span>
      </p>
    </li>
  );
}

// recordedModels are a phase's models with a recorded name, the most PRs first and equal PRs by
// the name a reader sees; the model with no recorded name is not one of them.
function recordedModels(rows: ModelRow[]): ModelRow[] {
  return rows
    .filter((row) => row.model !== UNKNOWN_MODEL)
    .sort((a, b) => b.prs - a.prs || modelName(a.model).localeCompare(modelName(b.model)));
}

type PhasesProps = { byModel: Record<Phase, ModelRow[]>; bar: number; project: string | null };

function Phases({ byModel, bar, project }: PhasesProps) {
  return (
    <div className="mt-[11px] space-y-5">
      {PHASES.map((phase) => {
        const named = recordedModels(byModel[phase]);
        const rest = named.length - TOP_MODELS;
        return (
          <div key={phase}>
            <h3 className={`${captionClass} text-ink2`}>{phase}</h3>
            {named.length > 0 ? (
              <>
                <ul>
                  {named
                    .slice(0, TOP_MODELS)
                    .map((row, rank) =>
                      rank === 0 ? (
                        <LeadModel key={row.model} phase={phase} row={row} bar={bar} />
                      ) : (
                        <CompactModel key={row.model} phase={phase} row={row} bar={bar} />
                      ),
                    )}
                </ul>
                {rest > 0 && (
                  <Link
                    to="/autonomy"
                    search={project === null ? undefined : { project }}
                    aria-label={`Show every ${phase} model on Autonomy`}
                    className={`${hitAreaFocus} -mb-2 flex min-h-11 w-fit items-center text-label leading-4 font-semibold text-accent`}
                  >
                    <span
                      className={`rounded-tag ${labelFocusRing}`}
                    >{`+${rest} more on Autonomy`}</span>
                  </Link>
                )}
              </>
            ) : (
              <p className="mt-3 text-label leading-4 font-semibold text-ink2">not recorded</p>
            )}
          </div>
        );
      })}
    </div>
  );
}

/** PhaseSlots holds each phase's heading and its first model's height while the figures load. */
export function PhaseSlots() {
  return (
    <div className="mt-3.5 space-y-5 border-t border-hair pt-[12.5px]">
      {PHASES.map((phase) => (
        <div key={phase}>
          <h3 className={`${captionClass} text-ink2`}>{phase}</h3>
          <div className="mt-3 h-15.75" />
        </div>
      ))}
    </div>
  );
}

type PhaseModelsProps = { figures: unknown; bar: number; project: string | null };

/**
 * PhaseModels lists each phase's three most used models with their median PR rewrite rate, the
 * first with its pooled rate too, and a link to Autonomy, carrying project, for the rest, from the
 * endpoint's rewrite figures. A median strictly above the bar is in the defer colour and says so in
 * words.
 */
export function PhaseModels({ figures, bar, project }: PhaseModelsProps) {
  const readable = isRewrite(figures);
  useEffect(() => {
    if (!readable) {
      console.error(
        "phaseModelsNotRead",
        "the autonomy endpoint answered rewrite figures of another shape",
      );
    }
  }, [readable]);
  if (!isRewrite(figures)) {
    return (
      <p role="alert" className="mt-5 text-label text-ink2">
        The models could not be read.
      </p>
    );
  }
  return <Phases byModel={figures.by_model} bar={bar} project={project} />;
}
