import { useLayoutEffect, useRef, useState, type ReactNode } from "react";
import {
  BAND_H,
  BAND_LABEL,
  CAP,
  PLOT_TOP,
  SIDE_W,
  TREND_TICKS,
  isCompact,
  padxFor,
  prKey,
  bandLabelSide,
  clippedPaths,
  dateGroups,
  mergeSlots,
  openOnTrend,
  placeDates,
  buildAxis,
  trendSlots,
  yOf,
} from "./axis";
import type { Axis } from "./axis";
import { ChartCard, ChartHeader } from "./chart-card";
import { referenceLabel, seriesLabel, textWidth, whole } from "./format";
import { Dot, RefLine, Ring, Triangle } from "./marks";
import { PrStrip, STRIP_PRS } from "./pr-strip";
import { sameRepository } from "../project-search";
import type { OpenPR, PR, Point } from "./types";

const GUTTER = 168;
// The gutter the strip keeps right of its plot for its size key, with no trend above it.
const KEY_GUTTER = 140;
const STRIP_LABELS_W = 64;
const MEASURED_HEAD = "How this is measured";
const MEASURED =
  "The rewrite rate is the lines changed by anyone other than the runner after it opened a PR, over the lines the runner wrote. Both are totalled over the last ten merged PRs, so a larger PR weighs more. Every merged runner PR counts, including one that merged itself, which usually has 0 owner lines. It measures human effort, not code quality.";
const NO_TREND = "The trend starts once ten PRs are measured.";

// The plot heights: the side layout's is tall enough for the measured note to sit
// above the reference label at the served 20% guideline.
const PH_SIDE = 300;
// The measured note's top in the gutter, and its least distance from the reference label.
const NOTE_TOP = 4;
const NOTE_GAP = 12;
const PH_UNDER = 200;
const PH_COMPACT = 170;

type TrendPlotProps = {
  axis: Axis;
  width: number;
  series: Point[];
  // The open PRs whose own rates are drawn as rings after the merged series.
  open?: OpenPR[];
  bar: number;
  height: number;
  // Whether the x axis is labelled with dates, or only says it is merge order.
  dates: boolean;
  // Whether the reference line's sample sits in the gutter right of the plot.
  sample: boolean;
  label: string;
};

type Box = { band: number; top: number; base: number; height: number };

function boxOf(plot: number, clipped: boolean, dates: boolean): Box {
  const top = clipped ? BAND_H : PLOT_TOP;
  return {
    band: clipped ? BAND_H : 0,
    top,
    base: top + plot,
    height: top + plot + 4 + (dates ? 44 : 30),
  };
}

// plotsOpenRate is whether an open PR's rate can be drawn: it has agent lines
// and a measured rate at or under the cap. One without it keeps its slot but
// draws no ring.
function plotsOpenRate(pr: OpenPR): pr is OpenPR & { rate_value: number } {
  return pr.rate_value !== null && pr.agent_lines > 0 && pr.rate_value <= CAP;
}

// TrendPlot draws a series on the shared merge axis: its line, cut where it
// crosses the 60% cap with a triangle in a labelled band for each value above it,
// the reference line at the bar, the dates the slots fall on and, after them, a
// ring for each open PR whose own rate can be plotted. A point with no rate is a
// gap, and no line reaches an open ring.
export function TrendPlot(props: TrendPlotProps) {
  const { axis, width, series, open = [], bar, height, dates, sample, label } = props;
  const byPR = new Map(series.map((point) => [prKey(point.repo, point.pr), point]));
  const openByPR = new Map(open.map((pr) => [prKey(pr.repo, pr.pr), pr]));
  const values = axis.slots.map((slot) => byPR.get(prKey(slot.repo, slot.pr))?.rate_value ?? null);
  const clippedIndexes = values.flatMap((v, i) => (v !== null && v > CAP ? [i] : []));
  const box = boxOf(height, clippedIndexes.length > 0, dates);
  const y = (value: number) => yOf(value, box.top, height, CAP);
  const dotR = axis.step > 14 ? 4 : 3.5;
  const labelSide = bandLabelSide(
    clippedIndexes.map((i) => axis.xOfIndex(i)),
    axis.x0,
    axis.x1,
  );
  const paths = clippedPaths(
    values.map((value, i) => (value === null ? null : { x: axis.xOfIndex(i), value })),
    y,
    box.top,
  );
  const openSlots = axis.slots.flatMap((slot, i) => (slot.open ? [{ slot, i }] : []));
  const openFirst = openSlots[0]?.i;
  const openLast = openSlots[openSlots.length - 1]?.i;
  const openLabelWidth = Math.max(textWidth("open", 12), textWidth("so far", 11));
  const openLabelX =
    openFirst === undefined || openLast === undefined
      ? null
      : Math.min(
          (axis.xOfIndex(openFirst) + axis.xOfIndex(openLast)) / 2,
          width - openLabelWidth / 2 - 2,
        );
  const labels = dates ? placeDates(dateGroups(axis.slots), axis) : [];
  // The open slots claim the right of the date row first, so a date that would
  // touch their label is left to the Data section.
  const dateLabels =
    openLabelX === null
      ? labels
      : labels.filter((date) => {
          const labelWidth = Math.max(
            textWidth(date.text, 12),
            date.merges > 1 ? textWidth(`${date.merges} merges`, 11) : 0,
          );
          return Math.abs(date.x - openLabelX) >= (labelWidth + openLabelWidth) / 2 + 6;
        });
  const groups = dates ? dateGroups(axis.slots) : [];

  return (
    <svg
      width={width}
      height={box.height}
      viewBox={`0 0 ${width} ${box.height}`}
      role="img"
      aria-label={label}
      data-chart="trend"
    >
      <g aria-hidden="true">
        {clippedIndexes.length > 0 && (
          <>
            <rect
              x={axis.x0}
              y={0}
              width={axis.x1 - axis.x0}
              height={BAND_H}
              className="fill-track"
            />
            {labelSide !== null && (
              <text
                x={labelSide === "start" ? axis.x0 + 8 : axis.x1 - 8}
                y={BAND_H / 2 + 4}
                textAnchor={labelSide}
                className="fill-ink2 text-cap"
              >
                {BAND_LABEL}
              </text>
            )}
          </>
        )}
        {TREND_TICKS.map((tick) => (
          <g key={tick}>
            <line x1={axis.x0} x2={axis.x1} y1={y(tick)} y2={y(tick)} className="stroke-hair" />
            <text x={axis.x0 - 8} y={y(tick) + 4} textAnchor="end" className="fill-ink2 text-cap">
              {Math.round(tick * 100)}%
            </text>
          </g>
        ))}
        <line
          x1={axis.x0}
          x2={axis.x1}
          y1={box.top}
          y2={box.top}
          strokeDasharray="3 3"
          className="stroke-ink2"
        />
        <RefLine x1={axis.x0} x2={axis.x1} y={y(Math.min(bar, CAP))} />
        {sample && <RefLine x1={axis.x1 + 12} x2={axis.x1 + 34} y={y(Math.min(bar, CAP))} />}
        {paths.map((path) => (
          <path
            key={path[0]?.x ?? 0}
            d={`M${path.map((v) => `${v.x.toFixed(2)} ${v.y.toFixed(2)}`).join(" L")}`}
            fill="none"
            strokeWidth={2}
            strokeLinejoin="round"
            strokeLinecap="round"
            className="stroke-accent"
          />
        ))}
        {values.map((value, i) => {
          const slot = axis.slots[i];
          if (value === null || slot === undefined) {
            return null;
          }
          return value > CAP ? (
            <Triangle
              key={prKey(slot.repo, slot.pr)}
              cx={axis.xOfIndex(i)}
              cy={BAND_H / 2 + 1}
              className="fill-accent"
              data-mark="trend-dot"
              data-repo={slot.repo}
              data-pr={slot.pr}
              data-rate={value}
              data-clipped=""
            />
          ) : (
            <Dot
              key={prKey(slot.repo, slot.pr)}
              cx={axis.xOfIndex(i)}
              cy={y(value)}
              r={dotR}
              data-mark="trend-dot"
              data-repo={slot.repo}
              data-pr={slot.pr}
              data-rate={value}
            />
          );
        })}
        <line x1={axis.x0} x2={axis.x1} y1={box.base} y2={box.base} className="stroke-ink2" />
        {axis.slots.map((slot, i) => (
          <line
            key={prKey(slot.repo, slot.pr)}
            x1={axis.xOfIndex(i)}
            x2={axis.xOfIndex(i)}
            y1={box.base}
            y2={box.base + 4}
            className="stroke-ink2"
          />
        ))}
        {openSlots.map(({ slot, i }) => {
          const pr = openByPR.get(prKey(slot.repo, slot.pr));
          if (pr === undefined || !plotsOpenRate(pr)) {
            return null;
          }
          return (
            <Ring
              key={prKey(slot.repo, slot.pr)}
              cx={axis.xOfIndex(i)}
              cy={y(pr.rate_value)}
              r={dotR}
              data-mark="open-dot"
              data-repo={pr.repo}
              data-pr={pr.pr}
              data-rate={pr.rate_value}
            />
          );
        })}
        {dates ? (
          <>
            {openLabelX !== null && (
              <>
                <text
                  x={openLabelX}
                  y={box.base + 4 + 22}
                  textAnchor="middle"
                  className="fill-ink2 text-cap font-semibold"
                  data-mark="open-label"
                >
                  open
                </text>
                <text
                  x={openLabelX}
                  y={box.base + 4 + 36}
                  textAnchor="middle"
                  className="fill-ink2 text-micro font-semibold"
                  data-mark="so-far"
                >
                  so far
                </text>
              </>
            )}
            {groups.map((group) => (
              <line
                key={group.first}
                x1={axis.xOfIndex(group.first) - 3}
                x2={axis.xOfIndex(group.last) + 3}
                y1={box.base + 9}
                y2={box.base + 9}
                className="stroke-ink2"
              />
            ))}
            {dateLabels.map((date) => (
              <g key={date.x}>
                <text
                  x={date.x}
                  y={box.base + 4 + (date.row === 0 ? 22 : 36)}
                  textAnchor="middle"
                  className="fill-ink2 text-cap font-semibold"
                  data-mark="date"
                >
                  {date.text}
                </text>
                {date.merges > 1 && (
                  <text
                    x={date.x}
                    y={box.base + 4 + 36}
                    textAnchor="middle"
                    className="fill-ink2 text-micro font-semibold"
                  >
                    {date.merges} merges
                  </text>
                )}
              </g>
            ))}
          </>
        ) : (
          <text x={axis.x0} y={box.base + 4 + 20} className="fill-ink2 text-cap">
            merge order, one step per merged PR
          </text>
        )}
      </g>
    </svg>
  );
}

type TrendCardProps = {
  series: Point[];
  prs: PR[];
  // The open PRs of the read, oldest opened first, drawn after the merged series.
  open?: OpenPR[];
  // The repository the read is scoped to, or null for every repository.
  repo?: string | null;
  bar: number;
  // The card's caption at the right of its title, and whatever sits at its top.
  aside: string;
  lead?: ReactNode;
};

// TrendCard is the trailing-ten trend with the per-PR strip under it. The strip has
// its own merge axis, so its ten PRs fill its width whatever the trend spans. Under
// ten measured PRs there is no series, so the trend is one line saying so.
export function TrendCard({
  series,
  prs,
  open = [],
  repo = null,
  bar,
  aside,
  lead,
}: TrendCardProps) {
  return (
    <ChartCard>
      {(width) => {
        const padx = padxFor(width);
        const compact = isCompact(width);
        const side = width >= SIDE_W;
        const hasTrend = series.length > 0;
        const scoped = repo === null ? open : open.filter((pr) => sameRepository(pr.repo, repo));
        const presented = openOnTrend(series, prs, scoped);
        const slots = hasTrend ? trendSlots(series, prs, presented) : mergeSlots(series, prs);
        const gutter = hasTrend ? (side ? GUTTER : 0) : KEY_GUTTER;
        const axis = buildAxis(slots, {
          width,
          padx,
          gutter,
          blank: hasTrend ? 0 : 1,
        });
        // Half a step in from each end keeps a dot off the axis labels; the desktop's wider label column
        // holds the model lanes' names.
        const stripAxis = buildAxis(mergeSlots([], prs.slice(0, STRIP_PRS)), {
          width,
          padx,
          gutter: 0,
          blank: 0.5,
          labels: compact ? undefined : STRIP_LABELS_W,
        });
        const height = side ? PH_SIDE : compact ? PH_COMPACT : PH_UNDER;
        const clipped = series.some((point) => point.rate_value !== null && point.rate_value > CAP);
        const refY = yOf(Math.min(bar, CAP), clipped ? BAND_H : PLOT_TOP, height, CAP);
        return (
          <>
            {lead !== undefined && (
              <div className="pb-3" style={{ paddingInline: padx }}>
                {lead}
              </div>
            )}
            {lead !== undefined && (
              <hr className="mx-0 border-hair" style={{ marginInline: padx }} />
            )}
            <div className={lead === undefined ? "" : "pt-4"}>
              <ChartHeader
                title={
                  compact
                    ? "trailing 10, after each PR"
                    : "trailing 10 rewrite rate, after each merged PR"
                }
                aside={aside}
                padx={padx}
              />
            </div>
            {hasTrend ? (
              <Trend
                axis={axis}
                width={width}
                series={series}
                open={presented}
                bar={bar}
                height={height}
                side={side}
                padx={padx}
                refY={refY}
              />
            ) : (
              <p className="mt-3 text-label text-muted" style={{ paddingInline: padx }}>
                {NO_TREND}
              </p>
            )}
            <hr className="mt-4 border-hair" style={{ marginInline: padx }} />
            <PrStrip
              axis={stripAxis}
              prs={prs}
              width={width}
              padx={padx}
              compact={compact}
              alone={!hasTrend}
            />
          </>
        );
      }}
    </ChartCard>
  );
}

type TrendProps = {
  axis: Axis;
  width: number;
  series: Point[];
  open: OpenPR[];
  bar: number;
  height: number;
  side: boolean;
  padx: number;
  // The reference line's height in the plot, which its gutter label is centred on.
  refY: number;
};

// Trend is the plot with its notes. Beside the plot, the measured note sits in the
// gutter where it ends NOTE_GAP above the reference label; where a higher guideline
// lifts the label into it, the note moves under the plot and the gutter keeps a hidden
// copy only to be measured.
function Trend({ axis, width, series, open, bar, height, side, padx, refY }: TrendProps) {
  const noteRef = useRef<HTMLDivElement>(null);
  const labelRef = useRef<HTMLParagraphElement>(null);
  const [inGutter, setInGutter] = useState(true);
  const drawnOpen = open.some(plotsOpenRate);

  useLayoutEffect(() => {
    const note = noteRef.current;
    const reference = labelRef.current;
    if (note === null || reference === null) {
      return;
    }
    const place = () =>
      setInGutter(NOTE_TOP + note.offsetHeight + NOTE_GAP <= refY - reference.offsetHeight / 2);
    place();
    const observer = new ResizeObserver(place);
    observer.observe(note);
    observer.observe(reference);
    return () => observer.disconnect();
  }, [refY, side, bar, width]);

  return (
    <>
      <div className="relative mt-3">
        <TrendPlot
          axis={axis}
          width={width}
          series={series}
          open={open}
          bar={bar}
          height={height}
          dates
          sample={side}
          label={seriesLabel(series, open)}
        />
        {side && (
          <>
            <div
              ref={noteRef}
              className={`absolute ${inGutter ? "" : "invisible"}`}
              style={{ left: axis.x1 + 12, top: NOTE_TOP, width: GUTTER - 18 }}
            >
              <MeasuredNote />
            </div>
            <p
              ref={labelRef}
              className="absolute text-label text-ink"
              style={{
                left: axis.x1 + 42,
                top: refY,
                width: GUTTER - 12 - 30,
                transform: "translateY(-50%)",
              }}
            >
              {referenceLabel(bar)}
            </p>
          </>
        )}
      </div>
      <div style={{ paddingInline: padx }}>
        <p className="mt-2 text-cap text-ink2">
          Axis capped at {whole(CAP)}. Triangles mark values above it.
        </p>
        {drawnOpen && (
          <p className="mt-2 flex items-center gap-x-2.5 text-cap text-ink">
            <svg width="12" height="12" aria-hidden="true" className="shrink-0">
              <circle
                cx="6"
                cy="6"
                r="4"
                strokeWidth={2}
                className="fill-card stroke-accent"
                data-mark="open-key"
              />
            </svg>
            open PR: its own rate so far, not in the trailing 10
          </p>
        )}
        {!side && <ReferenceLegend bar={bar} />}
        {!(side && inGutter) && (
          <div className="mt-3">
            <MeasuredNote />
          </div>
        )}
      </div>
    </>
  );
}

function MeasuredNote() {
  return (
    <>
      <p className="text-cap font-semibold text-ink">{MEASURED_HEAD}</p>
      <p className="mt-1 text-cap leading-4 text-ink2">{MEASURED}</p>
    </>
  );
}

// ReferenceLegend names the reference line under a chart that has no gutter for it.
function ReferenceLegend({ bar }: { bar: number }) {
  return (
    <p className="mt-2 flex items-center gap-x-2.5 text-cap text-ink">
      <svg width="20" height="4" aria-hidden="true" className="shrink-0 overflow-visible">
        <RefLine x1={1} x2={19} y={2} />
      </svg>
      {referenceLabel(bar)}
    </p>
  );
}
