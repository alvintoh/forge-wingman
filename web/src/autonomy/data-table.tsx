import { useId, useState, type ReactNode } from "react";
import { parsePull } from "../inbox/run";
import { PAGER_WIDE_QUERY, usePageSize } from "../page-size";
import { pageWindow } from "../page-window";
import { Pager } from "../pager";
import { sydneyDateTime } from "../sydney-date-time";
import { useMedia } from "../use-media";
import { prKey } from "./axis";
import {
  LINES_NOUN,
  NO_RATE,
  UNKNOWN_MODEL,
  count,
  countWord,
  isPrsWord,
  isRed,
  lastPrRepo,
  linesFigures,
  modelName,
  noAgentNote,
  percent,
  phaseWord,
  prsWord,
  servedRate,
  spreadText,
  trendWords,
  whole,
  windowAboveGuideline,
} from "./format";
import { PHASES } from "./types";
import type { Group, ModelRow, Phase, PR, RewriteView, SizeRow, Tile } from "./types";

// The house card, drawn 10px wider each side than the page's text on a phone, with 16px inside.
const CARD = "card-frame py-4 max-sm:-mx-2.5 max-sm:px-4";

const DEFINITIONS =
  "Rate is the rewrite rate: owner lines as a share of agent lines. Pooled is that rate over all of a group's lines; median PR is the middle PR's own rate; p90 PR is the rate nine PRs in ten stay at or under.";
const NO_PRS = "No PR is measured yet.";

const TILE_ROWS = ["trailing 30", "last 5", "last PR"];

type Column<T> = {
  head: string;
  render: (row: T) => ReactNode;
  // Numbers are mono and right-aligned beside the table's other figures.
  figure?: boolean;
  // Words too long for half a stacked row take the whole of it.
  long?: boolean;
};

type TableProps<T> = {
  title: string;
  columns: Column<T>[];
  rows: T[];
  rowKey: (row: T) => string;
};

// DataTable is one table of the Data section. Its first column heads each row, and
// below 768px a row stacks, each cell naming itself, so the table needs no sideways
// scroll on a phone.
function DataTable<T>({ title, columns, rows, rowKey }: TableProps<T>) {
  const wide = useMedia(PAGER_WIDE_QUERY);
  const [first, ...rest] = columns;
  if (first === undefined) {
    return null;
  }
  // The 5px at the left keeps a link's 3px focus ring and its 2px offset inside the scroller.
  return (
    <div className="-ml-[5px] overflow-x-auto pl-[5px]">
      <table className={`w-full text-label ${wide ? "" : "block"}`}>
        <caption
          className={`pb-1 text-left text-cap font-semibold text-ink2 ${wide ? "" : "block"}`}
        >
          {title}
        </caption>
        <thead className={wide ? undefined : "sr-only"}>
          <tr className="border-b border-hair text-left text-cap text-ink2">
            {columns.map((column) => (
              <th
                key={column.head}
                scope="col"
                className={`py-2 pr-4 font-semibold ${column.figure ? "text-right" : ""}`}
              >
                {column.head}
              </th>
            ))}
          </tr>
        </thead>
        <tbody className={wide ? undefined : "block"}>
          {rows.map((row) => (
            <tr
              key={rowKey(row)}
              className={`border-b border-hair ${wide ? "" : "grid grid-cols-2 gap-x-4 py-2"}`}
            >
              <th
                scope="row"
                className={`text-left font-normal ${
                  wide ? "py-2 pr-4" : "block py-1 pr-4 col-span-2"
                }`}
              >
                {first.render(row)}
              </th>
              {rest.map((column) => (
                <td
                  key={column.head}
                  className={`${
                    wide
                      ? "py-2 pr-4"
                      : "py-1 pr-0 before:text-cap before:text-ink2 before:content-[attr(data-label)]"
                  } ${column.figure && wide ? "text-right" : ""} ${
                    wide
                      ? ""
                      : column.long
                        ? "col-span-2 block before:block"
                        : "flex items-baseline justify-between gap-2"
                  }`}
                  data-label={column.head}
                >
                  <Figure on={column.figure}>{column.render(row)}</Figure>
                </td>
              ))}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

// Figure sets a number in mono, and leaves words, which are not figures, as they are. A PR
// count and "no rate" are dimmed words, and a count says it is under ten to a reader of the text.
function Figure({ on, children }: { on: boolean | undefined; children: ReactNode }) {
  const count = typeof children === "string" && isPrsWord(children);
  const figure =
    on &&
    (typeof children === "number" ||
      (typeof children === "string" && /\d/.test(children) && !count));
  const dim = count || children === NO_RATE;
  return (
    <span className={figure ? "font-mono" : dim ? "text-ink2 lg:whitespace-nowrap" : undefined}>
      {children}
      {count && <span className="sr-only"> (under ten PRs)</span>}
    </span>
  );
}

// Rate prints a rate as the endpoint printed it, red beside a triangle when it is
// above the guideline; the triangle is a picture, so its words follow it for a reader
// of the text.
function Rate({
  value,
  text,
  words,
  bar,
  red = isRed(value, bar),
}: {
  value: number | null;
  text: string | null;
  words: string;
  bar: number;
  // Whether it is drawn red: above the guideline, unless the caller holds it to a rule of its own.
  red?: boolean;
}) {
  const printed = servedRate(text, value, words);
  if (!red) {
    return (
      <span className={value === null ? "font-semibold" : "font-mono font-semibold"}>
        {printed}
      </span>
    );
  }
  return (
    <span className="inline-flex items-center gap-1.5 font-mono font-semibold text-stop">
      <svg width="10" height="10" viewBox="0 0 10 10" aria-hidden="true" className="shrink-0">
        <polygon points="5,0.5 0,9.5 10,9.5" className="fill-stop" />
      </svg>
      {printed}
      <span className="sr-only"> (above {whole(bar)})</span>
    </span>
  );
}

function PRNumber({ pr }: { pr: PR }) {
  if (parsePull(pr.pr_url) === null) {
    return <span className="font-mono font-semibold">#{pr.pr}</span>;
  }
  return (
    <a
      href={pr.pr_url}
      target="_blank"
      rel="noopener noreferrer"
      className="inline-flex min-h-11 min-w-11 items-center font-mono font-semibold text-accent underline"
    >
      #{pr.pr}
      <span className="sr-only"> (opens in a new tab)</span>
    </a>
  );
}

function modelCell(phase: Phase, id: string): ReactNode {
  return (
    <>
      <span>{phaseWord(phase, id)}</span>
      {modelName(id) !== id && (
        <span className="block font-mono text-micro wrap-anywhere text-ink2">{id}</span>
      )}
    </>
  );
}

type ModelTableRow = { phase: Phase; row: ModelRow };

function groupColumns(bar: number): Column<Group>[] {
  return [
    { head: "PRs", render: (g) => g.prs, figure: true },
    { head: "Owner lines", render: (g) => count(g.owner_lines), figure: true },
    { head: "Agent lines", render: (g) => count(g.agent_lines), figure: true },
    {
      head: "Pooled",
      render: (g) => <Rate value={g.rate_value} text={g.rate} words="no rate" bar={bar} />,
      figure: true,
    },
    { head: "Median PR", render: (g) => spreadText(g.median, g), figure: true },
    { head: "p90 PR", render: (g) => spreadText(g.p90, g), figure: true },
  ];
}

function joinNames(names: string[]): string {
  const last = names[names.length - 1];
  return names.length < 2 || last === undefined
    ? names.join("")
    : `${names.slice(0, -1).join(", ")} and ${last}`;
}

// noAgentNotes says which pooled rates carry PRs with no agent lines, once per
// figure the PRs account for, however many groups hold them.
function noAgentNotes(rewrite: RewriteView): string[] {
  const named: { name: string; group: Group }[] = [
    ...PHASES.flatMap((phase) =>
      rewrite.by_model[phase].map((row) => ({ name: phaseWord(phase, row.model), group: row })),
    ),
    ...rewrite.by_repo.map((repo) => ({ name: repo.repo, group: repo.average })),
  ];
  const byFigure = new Map<string, { prs: number; lines: number; names: string[] }>();
  for (const { name, group } of named) {
    if (noAgentNote(name, group) === null) {
      continue;
    }
    const key = `${group.no_agent_lines_prs}:${group.no_agent_owner_lines}`;
    const entry = byFigure.get(key) ?? {
      prs: group.no_agent_lines_prs,
      lines: group.no_agent_owner_lines,
      names: [],
    };
    if (!entry.names.includes(name)) {
      entry.names.push(name);
    }
    byFigure.set(key, entry);
  }
  return [...byFigure.values()].map(
    (entry) =>
      `${prsWord(entry.prs)} with no agent lines: ${count(entry.lines)} owner lines (in the ${joinNames(entry.names)} pooled rates).`,
  );
}

type PRField = {
  head: string;
  render: (pr: PR) => ReactNode;
  // A figure sits right-aligned beside the line's other figures.
  figure?: boolean;
  // Too wide for half a stacked row, so below 768 it takes the whole line.
  long?: boolean;
};

// MergedAt is a PR's merge on Sydney's clock, held to one line, or a dash where the text is no
// instant.
function MergedAt({ at }: { at: string }) {
  const text = sydneyDateTime(at);
  if (text === null) {
    return "-";
  }
  return (
    <time dateTime={at} className="font-mono whitespace-nowrap">
      {text}
    </time>
  );
}

// prFirstLine is a PR's first line: the record's numbers, newest first.
function prFirstLine(bar: number): PRField[] {
  return [
    {
      head: "Date Finished (AEST/AEDT)",
      render: (pr) => <MergedAt at={pr.merged_at} />,
      long: true,
    },
    { head: "Run", render: (pr) => <span className="font-mono whitespace-nowrap">{pr.run}</span> },
    { head: "Size", render: (pr) => <span className="font-mono">{pr.size}</span> },
    {
      head: "Agent lines",
      render: (pr) => <span className="font-mono">{count(pr.agent_lines)}</span>,
      figure: true,
    },
    {
      head: "Owner lines",
      render: (pr) => <span className="font-mono">{count(pr.owner_lines)}</span>,
      figure: true,
    },
    {
      head: "Rate",
      render: (pr) => <Rate value={pr.rate_value} text={pr.rate} words={pr.rate} bar={bar} />,
      figure: true,
    },
    {
      head: "Trailing 30",
      render: (pr) =>
        pr.trailing_10 === null ? (
          "-"
        ) : (
          <Rate
            value={pr.trailing_10_value}
            text={pr.trailing_10}
            words={pr.trailing_10}
            bar={bar}
          />
        ),
      figure: true,
    },
  ];
}

const PR_MODELS: { phase: Phase; head: string; of: (pr: PR) => string }[] = [
  { phase: "plan", head: "Plan", of: (pr) => pr.plan_model },
  { phase: "build", head: "Build", of: (pr) => pr.build_model },
  { phase: "review", head: "Review", of: (pr) => pr.review_model },
];

// PRModels names the model of each phase a PR ran, one to a line. A phase that did not run reads
// dim; a build with no single model reads in ink.
function PRModels({ pr, wide }: { pr: PR; wide: boolean }) {
  return (
    <dl>
      {PR_MODELS.map(({ phase, head, of }) => {
        const model = of(pr);
        return (
          <div
            key={phase}
            className={`flex gap-x-2 ${
              wide ? "text-cap leading-4" : "justify-between text-body leading-[26px]"
            }`}
          >
            <dt className={`shrink-0 text-ink2 ${wide ? "w-[46px]" : "w-auto text-cap"}`}>
              {head}
            </dt>
            <dd className={model === UNKNOWN_MODEL && phase !== "build" ? "text-ink2" : undefined}>
              {phaseWord(phase, model)}
            </dd>
          </div>
        );
      })}
    </dl>
  );
}

// The per-PR table's cells. From 768 a row is two lines: the figures, then the title beside the
// models, the headers on one line. Below 768 the row is a grid of two columns, the number and
// title over the figures as label-and-value pairs, then the models.
function firstCell(wide: boolean): string {
  return wide
    ? "pr-4 align-baseline last:pr-0"
    : "flex items-baseline justify-between gap-x-2 text-body leading-[26px] before:text-cap before:text-ink2 before:content-[attr(data-label)]";
}

function headCell(wide: boolean): string {
  return wide ? "font-semibold pr-4 whitespace-nowrap last:pr-0" : "font-semibold";
}

type PerPRTableProps = {
  prs: PR[];
  bar: number;
  // Whether a row's title line starts with its repository, which a list spanning more than one
  // needs, since a PR's number names it only within its repository.
  showRepo: boolean;
  // The id of the caption above the table, which names it.
  captionId: string;
  // The trailing-window tile, whose totals the pinned row above the PRs states on every page.
  pinned: Tile | undefined;
  wide: boolean;
};

// PerPRTable is the one table of every measured PR, newest first, under the pinned row: its first
// line is the record's numbers and its second the title and the models that ran it, so twelve
// figures fit the page's width. Below 768 each cell names itself and the record stacks into pairs.
function PerPRTable({ prs, bar, showRepo, captionId, pinned, wide }: PerPRTableProps) {
  const first = prFirstLine(bar);
  return (
    <table aria-labelledby={captionId} className={`mt-2 w-full text-label ${wide ? "" : "block"}`}>
      <thead className={wide ? undefined : "sr-only"}>
        <tr className="text-left text-cap text-ink2">
          <th scope="col" className={`${headCell(wide)} pt-2 pb-1`}>
            PR
          </th>
          {first.map((field) => (
            <th
              key={field.head}
              scope="col"
              className={`${headCell(wide)} pt-2 pb-1 ${field.figure ? "text-right" : ""}`}
            >
              {field.head}
            </th>
          ))}
        </tr>
        <tr className="border-b border-hair text-left text-cap text-ink2">
          <th scope="col" colSpan={5} className={`${headCell(wide)} pt-1 pb-2`}>
            Title
          </th>
        </tr>
      </thead>
      {pinned !== undefined && <PinnedRow tile={pinned} bar={bar} wide={wide} />}
      {prs.map((pr) => (
        <tbody
          key={prKey(pr.repo, pr.pr)}
          className={`border-b border-hair ${
            wide ? "" : "grid grid-cols-2 gap-x-4 pb-4 first-of-type:border-t"
          }`}
        >
          <tr className={wide ? undefined : "contents"}>
            <th
              scope="row"
              className={`text-left font-normal ${
                wide ? "pr-4 align-baseline" : "-order-2 col-span-2 text-body"
              }`}
            >
              <PRNumber pr={pr} />
            </th>
            {first.map((field) => (
              <td
                key={field.head}
                data-label={field.head}
                className={`${firstCell(wide)} ${field.figure && wide ? "text-right" : ""} ${
                  field.long && !wide ? "col-span-2" : ""
                }`}
              >
                {field.render(pr)}
              </td>
            ))}
          </tr>
          <tr className={wide ? undefined : "contents"}>
            <td
              colSpan={5}
              className={`wrap-anywhere ${
                wide
                  ? "pr-4 pb-2 align-top leading-[17px]"
                  : "-order-1 col-span-2 text-cap leading-[18px] text-ink2"
              }`}
            >
              {showRepo && (
                <span className="mr-2 font-mono text-micro whitespace-nowrap text-ink2">
                  {pr.repo}
                </span>
              )}
              {pr.title}
            </td>
            <td colSpan={3} className={wide ? "pb-2 align-top" : "order-1 col-span-2"}>
              <PRModels pr={pr} wide={wide} />
            </td>
          </tr>
        </tbody>
      ))}
    </table>
  );
}

// PinnedRow is the per-PR table's first row, "Last 30 PRs": the trailing-window tile's agent lines,
// owner lines and rate, red as the tile's is, the same on every page.
function PinnedRow({ tile, bar, wide }: { tile: Tile; bar: number; wide: boolean }) {
  return (
    <tbody
      className={`border-b-2 border-b-ink2 ${
        wide ? "" : "grid grid-cols-2 gap-x-4 border-t border-t-hair pb-2.5"
      }`}
    >
      <tr className={wide ? undefined : "contents"}>
        <th
          scope="row"
          colSpan={4}
          className={`text-left font-semibold text-ink ${
            wide ? "pr-4 align-baseline" : "col-span-2 text-body"
          }`}
        >
          <span className="inline-flex min-h-11 items-center">{pinnedLabel(tile.prs.length)}</span>
        </th>
        <td data-label="Agent lines" className={`${firstCell(wide)} ${wide ? "text-right" : ""}`}>
          <span className="font-mono font-semibold">{count(tile.agent_lines)}</span>
        </td>
        <td data-label="Owner lines" className={`${firstCell(wide)} ${wide ? "text-right" : ""}`}>
          <span className="font-mono font-semibold">{count(tile.owner_lines)}</span>
        </td>
        <td data-label="Rate" className={`${firstCell(wide)} ${wide ? "text-right" : ""}`}>
          <Rate
            value={tile.rate_value}
            text={tile.rate}
            words={tile.rate}
            bar={bar}
            red={windowAboveGuideline(tile, bar)}
          />
        </td>
        <td className={wide ? undefined : "hidden"} />
      </tr>
    </tbody>
  );
}

const PR_NOTES = [
  "Trailing 30 is the rewrite rate over the thirty merged PRs ending at that one, the trend chart's numbers; it starts at the thirtieth measured PR, so the oldest twenty-nine PRs show none.",
  "Plan, build and review are the strip's lanes in words.",
];
// pinnedLabel names the pinned row by the PRs its window holds: "Last 30 PRs".
function pinnedLabel(prs: number): string {
  return `Last ${prsWord(prs)}`;
}

// pinnedNote says what the pinned row totals, counted as its label counts.
function pinnedNote(prs: number): string {
  const newest = prs === 1 ? "the newest PR" : `the ${countWord(prs)} newest PRs`;
  return `${pinnedLabel(prs)} totals ${newest} on every page; its rate is the Trailing 30 on the tile.`;
}

type PagedPRsProps = { prs: PR[]; bar: number; showRepo: boolean; pinned: Tile | undefined };

// PagedPRs is the per-PR table's card: its caption, the pager, the notes and the rows, with a
// second pager 16px under the last row on a phone.
function PagedPRs({ prs, bar, showRepo, pinned }: PagedPRsProps) {
  const pageSize = usePageSize();
  const wide = useMedia(PAGER_WIDE_QUERY);
  const [page, setPage] = useState(0);
  const captionId = useId();
  // Five a page below 768 leaves fewer pages than ten, so a page kept across a width change can
  // sit past the last one: the window clamps it.
  const range = pageWindow(prs.length, page, pageSize);
  const rows = prs.slice(range.page * range.size, range.page * range.size + range.size);
  const notes = pinned === undefined ? PR_NOTES : [...PR_NOTES, pinnedNote(pinned.prs.length)];
  return (
    <div className={CARD}>
      <p id={captionId} className="text-cap font-semibold text-ink2">
        Newest first
      </p>
      {range.paged && (
        <div className="mt-2">
          <Pager
            noun="PRs"
            total={prs.length}
            page={range.page}
            pageSize={pageSize}
            onPage={setPage}
          />
        </div>
      )}
      {notes.map((note, i) => (
        <p
          key={note}
          className={`text-label leading-[18px] text-ink2 ${i === 0 ? "mt-4" : "mt-1.5"}`}
        >
          {note}
        </p>
      ))}
      <PerPRTable
        prs={rows}
        bar={bar}
        showRepo={showRepo}
        captionId={captionId}
        pinned={pinned}
        wide={wide}
      />
      {range.paged && !wide && (
        <div className="mt-4">
          <Pager
            noun="PRs"
            total={prs.length}
            page={range.page}
            pageSize={pageSize}
            onPage={setPage}
            announce={false}
          />
        </div>
      )}
    </div>
  );
}

type DataSectionProps = {
  rewrite: RewriteView;
  // Where the section sits on its page, which owns its place and the gaps around it.
  className?: string;
};

// DataSection holds the exact numbers behind every chart, which are the charts' text
// alternative: the three windows in words and the splits by size, model and repository in one
// card, then the per-PR table, paged, in another. A rate above the guideline is red with a triangle,
// and the legend says what red means. With no measured PR it says so in one card.
export function DataSection({ rewrite, className }: DataSectionProps) {
  const wide = useMedia(PAGER_WIDE_QUERY);
  const bar = rewrite.bars.guideline;
  const sizes = rewrite.by_size.filter((size) => size.prs > 0);
  const models: ModelTableRow[] = PHASES.flatMap((phase) =>
    rewrite.by_model[phase].map((row) => ({ phase, row })),
  );
  const tileRows = rewrite.tiles.map((tile, i) => ({ tile, label: TILE_ROWS[i] ?? "" }));
  const lastPR = rewrite.tiles[2]?.prs[0];
  const lastRepo = lastPR === undefined ? null : lastPrRepo(rewrite.prs, lastPR);
  const notes = noAgentNotes(rewrite);
  // A PR's number names it only within its repository, so rows show the repository where the
  // lists span more than one.
  const manyRepos = new Set(rewrite.prs.map((pr) => pr.repo)).size > 1;
  const measured = rewrite.prs.length > 0;
  // A trailing window with no PRs has nothing to pin.
  const trailing = rewrite.tiles[0];
  const pinned = trailing !== undefined && trailing.prs.length > 0 ? trailing : undefined;
  return (
    <section aria-labelledby="data-title" className={className}>
      <h2 id="data-title" className="text-head font-semibold text-ink">
        Data
      </h2>
      <p className="mt-1 text-body text-ink2">The exact numbers behind these charts.</p>
      {measured && (
        <>
          <p className="mt-2 text-label text-ink2">{DEFINITIONS}</p>
          <p className="mt-2 flex items-center gap-2 text-label text-ink2">
            <svg width="10" height="10" viewBox="0 0 10 10" aria-hidden="true">
              <polygon points="5,0.5 0,9.5 10,9.5" className="fill-stop" />
            </svg>
            red = above the {whole(bar)} guideline
          </p>
        </>
      )}
      {!measured && (
        <div className={`mt-4 ${CARD}`}>
          <p className="text-body text-ink2">{NO_PRS}</p>
        </div>
      )}
      {measured && (
        <div className={`mt-4 ${wide ? "space-y-6" : "space-y-5"}`}>
          <div className={`${CARD} space-y-6`}>
            <div>
              <DataTable
                title="Trend arrows, in words"
                rows={tileRows}
                rowKey={(entry) => entry.label}
                columns={[
                  {
                    head: "Tile",
                    render: (entry) =>
                      entry.label === "last PR" && lastPR !== undefined
                        ? `last PR ${lastRepo === null ? "" : `${lastRepo} `}#${lastPR}`
                        : entry.label,
                  },
                  {
                    head: "Now",
                    render: (entry) => entry.tile.rate,
                    figure: true,
                  },
                  {
                    head: "One PR earlier",
                    render: (entry) =>
                      entry.tile.previous_rate_value === null
                        ? "-"
                        : percent(entry.tile.previous_rate_value),
                    figure: true,
                  },
                  {
                    head: "Trend arrow, in words",
                    long: true,
                    render: (entry) => {
                      const trend = trendWords(entry.tile) ?? "no earlier window";
                      const lines = linesFigures(entry.tile);
                      return lines === null ? trend : `${trend}, ${lines} ${LINES_NOUN}`;
                    },
                  },
                ]}
              />
              <p className="mt-2 text-label text-ink2">
                Lower is better: up is red, down is green. Two moves the same way, the latest at
                least 0.5 points.
              </p>
            </div>
            <DataTable<SizeRow>
              title="By size"
              rows={sizes}
              rowKey={(size) => size.size}
              columns={[
                { head: "Size", render: (size) => size.size },
                { head: "PRs", render: (size) => size.prs, figure: true },
                {
                  head: "Pooled",
                  render: (size) => (
                    <Rate value={size.rate_value} text={size.rate} words="no rate" bar={bar} />
                  ),
                  figure: true,
                },
                {
                  head: "Median PR",
                  render: (size) => spreadText(size.median, size),
                  figure: true,
                },
                { head: "p90 PR", render: (size) => spreadText(size.p90, size), figure: true },
              ]}
            />
            <DataTable<ModelTableRow>
              title="By model"
              rows={models}
              rowKey={(entry) => `${entry.phase}:${entry.row.model}`}
              columns={[
                { head: "Role", render: (entry) => entry.phase },
                {
                  head: "Model",
                  render: (entry) => modelCell(entry.phase, entry.row.model),
                  long: true,
                },
                ...groupColumns(bar).map((column): Column<ModelTableRow> => ({
                  head: column.head,
                  figure: column.figure,
                  render: (entry) => column.render(entry.row),
                })),
                {
                  head: "Review-found",
                  render: (entry) => count(entry.row.review_found_lines),
                  figure: true,
                },
                {
                  head: "Owner-change",
                  render: (entry) => count(entry.row.owner_change_lines),
                  figure: true,
                },
                {
                  head: "Unlabelled",
                  render: (entry) => count(entry.row.unlabelled_lines),
                  figure: true,
                },
              ]}
            />
            <DataTable
              title="By repository"
              rows={rewrite.by_repo}
              rowKey={(repo) => repo.repo}
              columns={[
                { head: "Repository", render: (repo) => repo.repo },
                ...groupColumns(bar).map((column): Column<(typeof rewrite.by_repo)[number]> => ({
                  head: column.head,
                  figure: column.figure,
                  render: (repo) => column.render(repo.average),
                })),
              ]}
            />
            {notes.map((note) => (
              <p key={note} className="text-label text-ink2">
                {note}
              </p>
            ))}
          </div>
          <PagedPRs prs={rewrite.prs} bar={bar} showRepo={manyRepos} pinned={pinned} />
        </div>
      )}
    </section>
  );
}
