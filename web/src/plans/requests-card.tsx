import { useReducer } from "react";
import type { ChangeEvent, ReactNode } from "react";
import { captionClass } from "../caption";
import { PAGER_WIDE_QUERY, usePageSize } from "../page-size";
import { pageWindow } from "../page-window";
import { Pager } from "../pager";
import { useMedia } from "../use-media";
import { NO_FIGURE, dollars, peakWords, planName } from "./compare";
import { NativeSelect } from "./native-select";
import {
  INITIAL_SORT,
  SORT_COLUMNS,
  changeCard,
  costText,
  directionLabel,
  hasPublishedLimit,
  readOnText,
  requestModels,
  sortRequestModels,
} from "./requests";
import type { CardChange, CardState, RequestModel, Sort, SortDirection } from "./requests";
import { count, listedShapes } from "./view";
import type { Plan, PlansView, Tokens } from "./view";

const INTRO =
  "Counts assume only that model is used. Limits are shared, so using one leaves less for the others.";

const NO_LIMIT = "No limit published";

const ARROWS = {
  asc: "M4 10v-10M0 4l4 -4l4 4",
  desc: "M4 0v10M0 6l4 4l4 -4",
  none: "M1 3l3 -3l3 3M1 7l3 3l3 -3",
};

// SortArrow points the way a column runs, or both ways for a column that is not sorted.
function SortArrow({ direction }: { direction: SortDirection | "none" }) {
  return (
    <svg
      aria-hidden="true"
      width="8"
      height="10"
      viewBox="0 0 8 10"
      fill="none"
      stroke="currentColor"
      strokeWidth={direction === "none" ? 1.4 : 1.75}
      strokeLinecap="round"
      strokeLinejoin="round"
      className="shrink-0 overflow-visible"
    >
      <path d={ARROWS[direction]} />
    </svg>
  );
}

function Missing({ children }: { children: string }) {
  return <span className="font-sans font-normal text-ink2">{children}</span>;
}

function Limit({ micros }: { micros: number | null }) {
  return micros === null ? <Missing>{NO_LIMIT}</Missing> : dollars(micros);
}

function Requests({ requests }: { requests: number | null }) {
  return requests === null ? <Missing>{NO_FIGURE}</Missing> : count(requests);
}

type SortHeaderProps = {
  column: (typeof SORT_COLUMNS)[number];
  sort: Sort;
  onChange: (change: CardChange) => void;
};

// The label holds its semibold width at either weight, so neither it nor its arrow moves when its
// column becomes the sorted one.
function SortHeader({ column: { column, label }, sort, onChange }: SortHeaderProps) {
  const active = sort.column === column;
  const side = column === "model" ? "text-left" : "flex-row-reverse text-right";
  function choose() {
    onChange({ kind: "column", column });
  }
  return (
    <th
      scope="col"
      aria-sort={active ? (sort.direction === "asc" ? "ascending" : "descending") : undefined}
      className="p-0"
    >
      <button
        type="button"
        onClick={choose}
        className={`flex min-h-11 w-full cursor-pointer items-center gap-1.5 text-cap leading-4 tracking-[0.3px] whitespace-nowrap ${side} ${
          active ? "font-semibold text-ink" : "font-normal text-ink2"
        }`}
      >
        <span
          data-label={label}
          className="after:invisible after:block after:h-0 after:overflow-hidden after:font-semibold after:content-[attr(data-label)]"
        >
          {label}
        </span>
        <SortArrow direction={active ? sort.direction : "none"} />
      </button>
    </th>
  );
}

const CELL = "pt-3.25 text-right align-top font-mono text-label leading-4.5 text-ink";

function TableRow({ row }: { row: RequestModel }) {
  const cell = `${CELL} ${row.peak === null ? "pb-3" : "pb-2"}`;
  return (
    <tr className="border-b border-hair last:border-0">
      <th
        scope="row"
        className="pt-3.25 pr-4 text-left align-top font-mono text-label leading-4.5 font-semibold break-words text-ink"
      >
        {row.name}
      </th>
      <td className={cell}>
        <Limit micros={row.monthlyLimit} />
      </td>
      <td className={cell}>
        {costText(row.costPico)}
        {row.peak !== null && (
          <span className="block font-sans text-cap leading-4 text-ink2">
            {peakWords(row.peak.multiplier)}
          </span>
        )}
      </td>
      <td className={`${cell} font-semibold`}>
        <Requests requests={row.requests} />
        {row.peak !== null && row.peak.requests !== null && (
          <span className="block text-cap leading-4 font-normal text-ink2">
            {count(row.peak.requests)}
          </span>
        )}
      </td>
    </tr>
  );
}

function BlockLine({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="flex items-baseline justify-between gap-4 text-cap leading-4">
      <dt className="shrink-0 font-semibold tracking-[0.3px] text-ink2 first-letter:uppercase">
        {label}
      </dt>
      <dd className="min-w-0 text-right font-mono break-words text-ink">{children}</dd>
    </div>
  );
}

function BlockRow({ row }: { row: RequestModel }) {
  return (
    <li className="border-b border-hair pt-3.25 pb-2.25 last:border-0 last:pb-3.5">
      <h3 className="font-mono text-label leading-4.5 font-semibold break-words text-ink">
        {row.name}
      </h3>
      <dl className="mt-1.75 flex min-w-0 flex-col gap-y-2">
        <BlockLine label="Monthly limit">
          <Limit micros={row.monthlyLimit} />
        </BlockLine>
        <BlockLine label="Cost of this request">{costText(row.costPico)}</BlockLine>
        <BlockLine label="Requests a month">
          <Requests requests={row.requests} />
        </BlockLine>
        {row.peak !== null && row.peak.requests !== null && (
          <BlockLine label={peakWords(row.peak.multiplier)}>
            <span className="text-ink2">{count(row.peak.requests)}</span>
          </BlockLine>
        )}
      </dl>
    </li>
  );
}

type SortControlsProps = {
  id: string;
  sort: Sort;
  onChange: (change: CardChange) => void;
};

function SortControls({ id, sort, onChange }: SortControlsProps) {
  function changeColumn(event: ChangeEvent<HTMLSelectElement>) {
    const chosen = SORT_COLUMNS.find(({ column }) => column === event.target.value);
    if (chosen !== undefined) {
      onChange({ kind: "column", column: chosen.column });
    }
  }
  function flip() {
    onChange({ kind: "flip" });
  }
  return (
    <div className="mt-4.5 min-w-0">
      <label htmlFor={id} className={`${captionClass} mb-1.5 block leading-4 text-ink2`}>
        Sort by
      </label>
      <div className="flex min-w-0 items-center gap-2">
        <NativeSelect
          id={id}
          value={sort.column}
          onChange={changeColumn}
          className="relative min-w-0 flex-1"
          fontClass="font-sans"
        >
          {SORT_COLUMNS.map(({ column, label }) => (
            <option key={column} value={column}>
              {label}
            </option>
          ))}
        </NativeSelect>
        <button
          type="button"
          aria-label={directionLabel(sort)}
          onClick={flip}
          className="inline-flex size-12 shrink-0 cursor-pointer items-center justify-center rounded-tile border border-ink2 bg-ground text-ink transition-colors duration-150 hover:bg-track"
        >
          <SortArrow direction={sort.direction} />
        </button>
      </div>
    </div>
  );
}

type RequestsCardViewProps = {
  plan: Plan;
  tokens: Tokens;
  // The card's place among the page's requests cards, which keeps its ids unique.
  at: number;
  sort: Sort;
  page: number;
  pageSize: number;
  wide: boolean;
  onChange: (change: CardChange) => void;
};

/** RequestsCardView draws the card for a given sort, page and width, without holding hooks. */
export function RequestsCardView({
  plan,
  tokens,
  at,
  sort,
  page,
  pageSize,
  wide,
  onChange,
}: RequestsCardViewProps) {
  const titleId = `requests-card-${at}`;
  const planId = `requests-plan-${at}`;
  const name = planName(plan.plan);
  const sorted = sortRequestModels(requestModels(plan, tokens), sort);
  const range = pageWindow(sorted.length, page, pageSize);
  const shown = sorted.slice(range.page * range.size, (range.page + 1) * range.size);
  const readOn = readOnText(plan.limits_read_on);

  function turnPage(next: number) {
    onChange({ kind: "page", page: next });
  }

  return (
    <section
      aria-labelledby={`${titleId} ${planId}`}
      className="card-frame pt-6 pb-2 max-sm:-mx-2.5"
    >
      <div className="flex min-w-0 flex-wrap items-baseline justify-between gap-x-4 gap-y-1">
        <h2 id={titleId} className={`${captionClass} leading-5 text-ink2`}>
          Requests a month
        </h2>
        <p id={planId} className="min-w-0 text-cap leading-4 break-words text-ink2">
          {name}
        </p>
      </div>
      <p className="mt-1.75 text-cap leading-4 text-ink2">
        {readOn === null ? INTRO : `${INTRO} ${readOn}`}
      </p>
      {!wide && <SortControls id={`requests-sort-${at}`} sort={sort} onChange={onChange} />}
      {range.paged && (
        <div className={wide ? "mt-2" : "mt-3.5"}>
          <Pager
            noun="Models"
            label={`${name} models pages`}
            total={sorted.length}
            page={range.page}
            pageSize={pageSize}
            onPage={turnPage}
          />
        </div>
      )}
      {wide ? (
        <table className="mt-3 w-full table-fixed border-collapse">
          <colgroup>
            <col />
            <col className="w-30" />
            <col className="w-[22.2%]" />
            <col className="w-[20.1%]" />
          </colgroup>
          <thead>
            <tr className="border-b border-hair">
              {SORT_COLUMNS.map((column) => (
                <SortHeader key={column.column} column={column} sort={sort} onChange={onChange} />
              ))}
            </tr>
          </thead>
          <tbody>
            {shown.map((row) => (
              <TableRow key={row.id} row={row} />
            ))}
          </tbody>
        </table>
      ) : (
        <ul className="mt-2 min-w-0">
          {shown.map((row) => (
            <BlockRow key={row.id} row={row} />
          ))}
        </ul>
      )}
    </section>
  );
}

type RequestsCardProps = {
  plan: Plan;
  stage: string;
  tokens: Tokens;
  at?: number;
  // The state to start from, the opening sort on the first page unless a test says.
  initial?: Partial<CardState>;
};

/**
 * RequestsCard lists a plan's priced models and how many requests of the chosen stage's shape each
 * one's monthly limit buys: a sortable, paged table from 768px and a paged block per model below
 * it. The card keeps its sort across the request shape and width, and returns to page one when the
 * shape changes.
 */
export function RequestsCard({ plan, stage, tokens, at = 0, initial }: RequestsCardProps) {
  const pageSize = usePageSize();
  const wide = useMedia(PAGER_WIDE_QUERY);
  const shape = `${stage}:${tokens.fresh}:${tokens.cached}:${tokens.output}`;
  const [state, onChange] = useReducer(changeCard, {
    sort: INITIAL_SORT,
    page: 0,
    shape,
    ...initial,
  });
  // React renders again with the new state before it draws, so the old page never shows.
  if (state.shape !== shape) {
    onChange({ kind: "shape", shape });
  }
  return (
    <RequestsCardView
      plan={plan}
      tokens={tokens}
      at={at}
      sort={state.sort}
      page={state.page}
      pageSize={pageSize}
      wide={wide}
      onChange={onChange}
    />
  );
}

type RequestsCardsProps = {
  view: PlansView;
  stage: string | null;
};

/**
 * RequestsCards draws one requests card per plan that publishes a model limit, using the
 * catalogue already read so the cards stay while the comparison reloads or fails. No stage with a
 * recorded request means no card.
 */
export function RequestsCards({ view, stage }: RequestsCardsProps) {
  const listed = listedShapes(view).find((shape) => shape.stage === stage);
  if (listed === undefined) {
    return null;
  }
  const plans = view.plans.filter(hasPublishedLimit);
  return (
    <>
      {plans.map((plan, at) => (
        <RequestsCard
          key={plan.plan}
          plan={plan}
          stage={listed.stage}
          tokens={listed.tokens}
          at={at}
        />
      ))}
    </>
  );
}
