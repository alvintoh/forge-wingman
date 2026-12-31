import { padxFor } from "./axis";
import { ChartCard, ChartHeader } from "./chart-card";
import { SPLIT_KINDS, UNKNOWN_MODEL, modelName } from "./format";
import { Diamond, Swatch } from "./marks";
import { FOLD_BAR_H, StageCard } from "./metric-rows";
import { PHASES } from "./types";
import type { ByModel as ByModelView, ReviewOthers } from "./types";

// The words under the three cards: what their figures are, and how they are read.
const LEGEND_NOTE =
  "Each bar is the model's pooled rate: the owner lines over the agent lines of the PRs it ran. Median and p90 are the spread of those PRs' own rates, served from ten PRs.";

const AREA_WORDS: Record<string, string> = { infra: "infrastructure" };

function areasWord(names: string[]): string {
  const words = names.map((name) => AREA_WORDS[name] ?? name.replaceAll("-", " "));
  if (words.length <= 1) return words.join("");
  return `${words.slice(0, -1).join(", ")} and ${words[words.length - 1]}`;
}

function joinClauses(clauses: string[]): string {
  if (clauses.length === 1) return clauses[0] ?? "";
  if (clauses.length === 2) return `${clauses[0]}, and ${clauses[1]}`;
  return `${clauses.slice(0, -1).join("; ")}; and ${clauses[clauses.length - 1]}`;
}

// reviewOthersLine words the models that review beside the main reviewer: each
// area specialist's first model with the areas it checks, and the first
// findings re-check model with what it checks.
function reviewOthersLine(others: ReviewOthers | undefined): string | null {
  if (others === undefined) return null;
  const groups: { model: string; areas: string[] }[] = [];
  for (const area of others.areas) {
    if (area.model === "") continue;
    let group = groups.find((g) => g.model === area.model);
    if (group === undefined) {
      group = { model: area.model, areas: [] };
      groups.push(group);
    }
    group.areas.push(area.name);
  }
  const fix = others.fix_review;
  const clauses = groups.map((group) => {
    const name = modelName(group.model);
    const checked = `${areasWord(group.areas)} changes`;
    return group.model === fix
      ? `${name} also checks ${checked}, and fixes`
      : `${name} also checks ${checked}`;
  });
  if (fix !== "" && !groups.some((group) => group.model === fix)) {
    clauses.push(`${modelName(fix)} re-checks fixes`);
  }
  if (clauses.length === 0) return null;
  return `Main reviewer only. ${joinClauses(clauses)}.`;
}

type ByModelProps = { byModel: ByModelView };

// ByModel is each stage's models in a card of its own, numbered in the order a run
// takes them, and a slim card below holding the legend and the measured-figures note.
// Its label sits above the cards, level with the cards' content.
export function ByModel({ byModel }: ByModelProps) {
  const reviewLine = reviewOthersLine(byModel.review_others);
  return (
    <div>
      <div className="px-[7px] sm:px-[27px]">
        <ChartHeader title="by model" aside="bar = pooled rate" padx={0} />
      </div>
      <div className="mt-2.5 space-y-4 lg:space-y-6">
        {PHASES.map((phase, i) => {
          const rows = byModel[phase];
          if (rows.length === 0) return null;
          const total = rows.reduce((sum, row) => sum + row.prs, 0);
          const through = rows.reduce(
            (sum, row) => sum + (row.model === UNKNOWN_MODEL ? 0 : row.prs),
            0,
          );
          return (
            <ChartCard key={phase}>
              {(width) => (
                <>
                  <StageCard
                    numeral={i + 1}
                    phase={phase}
                    through={through}
                    total={total}
                    models={rows}
                    width={width}
                  />
                  {phase === "review" && reviewLine !== null && (
                    <p
                      className="mt-2 text-cap break-words text-muted"
                      style={{ paddingInline: padxFor(width) }}
                    >
                      {reviewLine}
                    </p>
                  )}
                </>
              )}
            </ChartCard>
          );
        })}
        <ChartCard>{(width) => <LegendCard width={width} />}</ChartCard>
      </div>
    </div>
  );
}

// LegendCard is the slim card under the stages: the split's swatches, the marks the
// cards draw, and how the figures are measured.
function LegendCard({ width }: { width: number }) {
  return (
    <div style={{ paddingInline: padxFor(width) }}>
      <ul className="flex flex-wrap items-center gap-x-5 gap-y-1 text-cap text-ink">
        {SPLIT_KINDS.map((kind) => (
          <li key={kind} className="flex items-center gap-1.5">
            <Swatch kind={kind} />
            {kind}
          </li>
        ))}
        <li className="flex items-center gap-1.5">
          <svg width="30" height="12" aria-hidden="true" className="overflow-visible">
            <line x1="6" x2="24" y1="6" y2="6" strokeWidth={1.5} className="stroke-ink" />
            <Diamond cx={6} cy={6} r={5} />
          </svg>
          median PR, line to p90 PR
        </li>
        <li className="flex items-center gap-1.5">
          <svg width="10" height={FOLD_BAR_H} aria-hidden="true">
            <rect width="10" height={FOLD_BAR_H} className="fill-muted" />
          </svg>
          other models, pooled
        </li>
      </ul>
      <p className="mt-2 text-cap text-ink2">{LEGEND_NOTE}</p>
    </div>
  );
}
