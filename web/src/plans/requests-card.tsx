import { useState } from "react";
import { captionClass } from "../caption";
import { PAGER_WIDE_QUERY, usePageSize } from "../page-size";
import { pageWindow } from "../page-window";
import { Pager } from "../pager";
import { useMedia } from "../use-media";
import { NO_FIGURE, dollars, planName } from "./compare";
import { NativeSelect } from "./native-select";
import {
  INITIAL_SORT,
  SORT_COLUMNS,
  costText,
  directionLabel,
  hasPublishedLimit,
  nextSort,
  peakLine,
  readOnText,
  requestModels,
  sortRequestModels,
} from "./requests";
import type { Sort, SortColumn, RequestModel } from "./requests";
import { count, listedShapes } from "./view";
import type { Plan, PlansView, Tokens } from "./view";

const INTRO =
  "Counts assume only that model is used. Limits are shared, so using one leaves less for the others.";

const NO_LIMIT = "No limit published";

type RequestsCardProps = {
  plan: Plan;
  stage: string;
  tokens: Tokens;
  at?: number;
};

function SortArrow({ direction }: { direction: "asc" | "desc" }) {
  return (
    <svg
      aria-hidden="true"
      width="8"
      height="10"
      viewBox="0 0 8 10"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.5"
      strokeLinecap="round"
      strokeLinejoin="round"
      className="shrink-0"
    >
      <path d={direction === "asc" ? "M4 8.5V1.5M1 4.5l3 -3l3 3" : "M4 1.5v7M1 5.5l3 3l3 -3"} />
    </svg>
  );
}

function Requests({ row }: { row: RequestModel }) {
  const peak = peakLine(row);
  return (
    <>
      <span>{row.requests === null ? NO_FIGURE : count(row.requests)}</span>
      {peak !== null && <span className="block text-cap leading-4 text-ink2">{peak}</span>}
    </>
  );
}

function BlockRow({ row }: { row: RequestModel }) {
  return (
    <li className="border-b border-hair py-3 last:border-0">
      <dl className="flex min-w-0 flex-col gap-y-1">
        <div className="flex items-baseline justify-between gap-4">
          <dt className="shrink-0 text-cap leading-4 text-ink2">Model</dt>
          <dd className="min-w-0 text-right font-mono text-label leading-4.5 font-semibold break-words text-ink">
            {row.name}
          </dd>
        </div>
        <div className="flex items-baseline justify-between gap-4">
          <dt className="shrink-0 text-cap leading-4 text-ink2">Monthly limit</dt>
          <dd className="min-w-0 text-right font-mono text-label leading-4.5 break-words text-ink">
            {row.monthlyLimit === null ? NO_LIMIT : dollars(row.monthlyLimit)}
          </dd>
        </div>
        <div className="flex items-baseline justify-between gap-4">
          <dt className="shrink-0 text-cap leading-4 text-ink2">Cost of this request</dt>
          <dd className="min-w-0 text-right font-mono text-label leading-4.5 break-words text-ink">
            {costText(row.costPico)}
          </dd>
        </div>
        <div className="flex items-baseline justify-between gap-4">
          <dt className="shrink-0 text-cap leading-4 text-ink2">Requests a month</dt>
          <dd className="min-w-0 text-right font-mono text-label leading-4.5 break-words text-ink">
            <Requests row={row} />
          </dd>
        </div>
      </dl>
    </li>
  );
}

/**
 * RequestsCard lists a plan's priced models and how many requests of the chosen stage's shape
 * each one's monthly limit buys: a sortable, paged table from 768px and a paged block per model
 * below it. The card keeps its sort across the request shape and width, and returns to page one
 * when the shape changes.
 */
export function RequestsCard({ plan, stage, tokens, at = 0 }: RequestsCardProps) {
  const titleId = `requests-card-${at}`;
  const sortId = `requests-sort-${at}`;
  const name = planName(plan.plan);
  const pageSize = usePageSize();
  const wide = useMedia(PAGER_WIDE_QUERY);
  const [sort, setSort] = useState<Sort>(INITIAL_SORT);
  const [page, setPage] = useState(0);
  const shapeKey = `${stage}:${tokens.fresh}:${tokens.cached}:${tokens.output}`;
  const [seenShape, setSeenShape] = useState(shapeKey);
  if (seenShape !== shapeKey) {
    setSeenShape(shapeKey);
    setPage(0);
  }
  const currentPage = seenShape === shapeKey ? page : 0;
  const rows = requestModels(plan, tokens);
  const sorted = sortRequestModels(rows, sort);
  const range = pageWindow(sorted.length, currentPage, pageSize);
  const shown = sorted.slice(range.page * range.size, range.page * range.size + range.size);
  const readOn = readOnText(plan.limits_read_on);

  function chooseColumn(column: SortColumn) {
    setSort((now) => nextSort(now, column));
    setPage(0);
  }

  function changeColumn(event: React.ChangeEvent<HTMLSelectElement>) {
    chooseColumn(event.target.value as SortColumn);
  }

  function toggleDirection() {
    setSort((now) => ({
      column: now.column,
      direction: now.direction === "asc" ? "desc" : "asc",
    }));
    setPage(0);
  }

  return (
    <section aria-labelledby={titleId} className="card-frame pt-6 pb-4 max-sm:-mx-2.5">
      <div className="flex min-w-0 flex-wrap items-baseline justify-between gap-x-4 gap-y-1">
        <h2 id={titleId} className={`${captionClass} leading-5 text-ink2`}>
          Requests a month
        </h2>
        <p className="min-w-0 text-head leading-5 font-semibold break-words text-ink">{name}</p>
      </div>
      <p className="mt-2 text-label leading-4.5 text-ink2">{INTRO}</p>
      {readOn !== null && <p className="mt-1 text-label leading-4.5 text-ink2">{readOn}</p>}
      {!wide && (
        <div className="mt-4 min-w-0">
          <label htmlFor={sortId} className={`${captionClass} mb-1.5 block leading-4 text-ink2`}>
            Sort by
          </label>
          <div className="flex min-w-0 items-center gap-2">
            <NativeSelect
              id={sortId}
              value={sort.column}
              onChange={changeColumn}
              className="relative min-w-0 flex-1"
            >
              {SORT_COLUMNS.map((column) => (
                <option key={column.column} value={column.column}>
                  {column.label}
                </option>
              ))}
            </NativeSelect>
            <button
              type="button"
              aria-label={directionLabel(sort)}
              onClick={toggleDirection}
              className="inline-flex h-11 w-11 shrink-0 cursor-pointer items-center justify-center rounded-tile border border-ink2 bg-ground text-ink transition-colors duration-150 hover:bg-track"
            >
              <SortArrow direction={sort.direction} />
            </button>
          </div>
        </div>
      )}
      {range.paged && (
        <div className="mt-4">
          <Pager
            noun="Models"
            label={`${name} models pages`}
            total={sorted.length}
            page={range.page}
            pageSize={pageSize}
            onPage={setPage}
          />
        </div>
      )}
      {wide ? (
        <table className="mt-3 w-full table-fixed border-collapse text-left">
          <colgroup>
            <col className="w-[27%]" />
            <col className="w-[23%]" />
            <col className="w-[23%]" />
            <col />
          </colgroup>
          <thead>
            <tr className="border-b border-hair">
              {SORT_COLUMNS.map((column) => {
                const active = sort.column === column.column;
                const numeric = column.column !== "model";
                return (
                  <th
                    key={column.column}
                    scope="col"
                    aria-sort={
                      active ? (sort.direction === "asc" ? "ascending" : "descending") : undefined
                    }
                    className="p-0 align-bottom text-cap leading-4 font-semibold text-ink2"
                  >
                    <button
                      type="button"
                      onClick={() => chooseColumn(column.column)}
                      className={`flex min-h-11 w-full cursor-pointer items-center gap-1.5 px-1 text-cap leading-4 font-semibold text-ink2 ${
                        numeric ? "justify-end text-right" : "text-left"
                      }`}
                    >
                      <span>{column.label}</span>
                      {active && <SortArrow direction={sort.direction} />}
                    </button>
                  </th>
                );
              })}
            </tr>
          </thead>
          <tbody>
            {shown.map((row) => (
              <tr key={row.id} className="border-b border-hair last:border-0">
                <th
                  scope="row"
                  className="py-3 pr-4 text-left align-top font-mono text-label leading-4.5 font-semibold break-words text-ink"
                >
                  {row.name}
                </th>
                <td className="py-3 pr-4 text-right align-top font-mono text-label leading-4.5 break-words text-ink">
                  {row.monthlyLimit === null ? NO_LIMIT : dollars(row.monthlyLimit)}
                </td>
                <td className="py-3 pr-4 text-right align-top font-mono text-label leading-4.5 break-words text-ink">
                  {costText(row.costPico)}
                </td>
                <td className="py-3 text-right align-top font-mono text-label leading-4.5 break-words text-ink">
                  <Requests row={row} />
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      ) : (
        <ul className="mt-0 min-w-0">
          {shown.map((row) => (
            <BlockRow key={row.id} row={row} />
          ))}
        </ul>
      )}
    </section>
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
