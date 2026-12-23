import { NO_FIGURE, peakWords } from "./compare";
import { count, modelName, UNCONFIRMED } from "./view";
import type { Plan, PricedModel, Rates, Tokens } from "./view";

/** The columns the requests card sorts by. */
export type SortColumn = "model" | "monthly_limit" | "cost" | "requests";

/** Which way a sorted column runs. */
export type SortDirection = "asc" | "desc";

/** The column and direction the card's rows are sorted by. */
export type Sort = { column: SortColumn; direction: SortDirection };

/** The columns in their drawn order, with the label each heads. */
export const SORT_COLUMNS: { column: SortColumn; label: string }[] = [
  { column: "model", label: "Model" },
  { column: "monthly_limit", label: "Monthly limit" },
  { column: "cost", label: "Cost of this request" },
  { column: "requests", label: "Requests a month" },
];

/** The card opens sorted by requests a month, most first. */
export const INITIAL_SORT: Sort = { column: "requests", direction: "desc" };

/** One priced model as the card lists it, with its exact off-peak cost and request counts. */
export type RequestModel = {
  id: string;
  name: string;
  monthlyLimit: number | null;
  costPico: number;
  requests: number | null;
  peakMultiplier: number | null;
  peakRequests: number | null;
};

const PICO_PER_MICRO = 1_000_000;
const PICO_PER_FIVE_DECIMALS = 10_000_000;
const FIVE_PLACES = 100_000;

const MONTHS = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];

type Decimal = { digits: bigint; scale: number };

// decimalOf reads a rate's decimal string as an exact integer and decimal place count.
function decimalOf(value: number): Decimal {
  const [mantissa = "0", power = "0"] = String(value).toLowerCase().split("e");
  const negative = mantissa.startsWith("-");
  const unsigned = negative ? mantissa.slice(1) : mantissa;
  const [whole = "0", fraction = ""] = unsigned.split(".");
  let digits = BigInt(`${whole}${fraction}`);
  let scale = fraction.length - Number(power);
  if (scale < 0) {
    digits *= 10n ** BigInt(-scale);
    scale = 0;
  }
  return { digits: negative ? -digits : digits, scale };
}

function contextRates(model: PricedModel, tokens: Tokens): Rates {
  const context = tokens.fresh + tokens.cached;
  const above = model.above;
  if (above !== null && context > above.context_tokens) {
    return above;
  }
  return model;
}

/**
 * requestCostPico is one request's cost in whole picodollars at the model's chosen tier,
 * rounding only the exact total as the server does.
 */
export function requestCostPico(model: PricedModel, tokens: Tokens, multiplier = 1): number {
  const rates = contextRates(model, tokens);
  const input = decimalOf(rates.input_usd_per_mtok);
  const output = decimalOf(rates.output_usd_per_mtok);
  const cacheRead = decimalOf(rates.cache_read_usd_per_mtok);
  const scale = Math.max(input.scale, output.scale, cacheRead.scale);
  const scaled = (rate: Decimal) => rate.digits * 10n ** BigInt(scale - rate.scale);
  const tokenCost =
    BigInt(tokens.fresh) * scaled(input) +
    BigInt(tokens.cached) * scaled(cacheRead) +
    BigInt(tokens.output) * scaled(output);
  const peak = decimalOf(multiplier);
  const numerator = tokenCost * peak.digits * 1_000_000n;
  const denominator = 10n ** BigInt(scale + peak.scale);
  return Number((numerator * 2n + denominator) / (2n * denominator));
}

/** requestsWithin is how many whole requests a monthly limit buys at a cost. */
export function requestsWithin(limitMicros: number | null, costPico: number): number | null {
  if (limitMicros === null || costPico <= 0) {
    return null;
  }
  const numerator = BigInt(limitMicros) * BigInt(PICO_PER_MICRO);
  return Number(numerator / BigInt(costPico));
}

/** requestModels lists every priced model of a plan with the request shape's costs and counts. */
export function requestModels(plan: Plan, tokens: Tokens): RequestModel[] {
  return plan.models.map((model) => {
    const monthlyLimit = model.monthly_limit_micros ?? null;
    const costPico = requestCostPico(model, tokens);
    const peakMultiplier = model.peak?.multiplier ?? null;
    return {
      id: model.model,
      name: modelName(plan.plan, model.model),
      monthlyLimit,
      costPico,
      requests: requestsWithin(monthlyLimit, costPico),
      peakMultiplier,
      peakRequests:
        peakMultiplier === null
          ? null
          : requestsWithin(monthlyLimit, requestCostPico(model, tokens, peakMultiplier)),
    };
  });
}

/** hasPublishedLimit is whether a plan publishes a monthly limit for any of its models. */
export function hasPublishedLimit(plan: Plan): boolean {
  return plan.models.some(
    (model) => model.monthly_limit_micros !== null && model.monthly_limit_micros !== undefined,
  );
}

/** nextSort gives a column's first direction, or reverses the direction already set. */
export function nextSort(now: Sort, column: SortColumn): Sort {
  if (now.column === column) {
    return { column, direction: now.direction === "asc" ? "desc" : "asc" };
  }
  const direction: SortDirection =
    column === "monthly_limit" || column === "requests" ? "desc" : "asc";
  return { column, direction };
}

function compareNames(a: RequestModel, b: RequestModel): number {
  return a.name.localeCompare(b.name);
}

function sortValue(row: RequestModel, column: Exclude<SortColumn, "model">): number | null {
  if (column === "monthly_limit") {
    return row.monthlyLimit;
  }
  if (column === "cost") {
    return row.costPico;
  }
  return row.requests;
}

/**
 * sortRequestModels orders every row by the sort: the named column in its direction, equal
 * values and ties by model name, and an unpublished limit or count last both ways.
 */
export function sortRequestModels(rows: readonly RequestModel[], sort: Sort): RequestModel[] {
  const direction = sort.direction === "asc" ? 1 : -1;
  return [...rows].sort((a, b) => {
    if (sort.column === "model") {
      return compareNames(a, b) * direction;
    }
    const left = sortValue(a, sort.column);
    const right = sortValue(b, sort.column);
    if (left === null && right === null) {
      return compareNames(a, b);
    }
    if (left === null) {
      return 1;
    }
    if (right === null) {
      return -1;
    }
    if (left === right) {
      return compareNames(a, b);
    }
    return (left - right) * direction;
  });
}

/** costText writes a picodollar cost as dollars to five decimal places. */
export function costText(pico: number): string {
  const units = Math.round(pico / PICO_PER_FIVE_DECIMALS);
  const whole = Math.floor(units / FIVE_PLACES);
  const rest = String(units % FIVE_PLACES).padStart(5, "0");
  return `$${count(whole)}.${rest}`;
}

/** directionWords names the current direction for the narrow control's label. */
export function directionWords(sort: Sort): string {
  if (sort.column === "model") {
    return sort.direction === "asc" ? "A to Z" : "Z to A";
  }
  return sort.direction === "desc" ? "highest first" : "lowest first";
}

/** directionLabel is the accessible name of the direction button. */
export function directionLabel(sort: Sort): string {
  return `Sort direction, ${directionWords(sort)}`;
}

/** readOnText words a real yyyy-mm-dd limits read date, or null when absent or unreadable. */
export function readOnText(value: unknown): string | null {
  if (typeof value !== "string" || value === UNCONFIRMED) {
    return null;
  }
  const match = /^(\d{4})-(\d{2})-(\d{2})$/.exec(value);
  if (match === null) {
    return null;
  }
  const year = Number(match[1]);
  const month = Number(match[2]);
  const day = Number(match[3]);
  const leap = year % 4 === 0 && (year % 100 !== 0 || year % 400 === 0);
  const days = [31, leap ? 29 : 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31][month - 1];
  if (month < 1 || month > 12 || day < 1 || days === undefined || day > days) {
    return null;
  }
  return `Read ${day} ${MONTHS[month - 1]} ${match[1]}.`;
}

/** peakLine is the second requests line a peak-priced model carries. */
export function peakLine(row: RequestModel): string | null {
  if (row.peakMultiplier === null) {
    return null;
  }
  const value = row.peakRequests === null ? NO_FIGURE : count(row.peakRequests);
  return `${value} ${peakWords(row.peakMultiplier)}`;
}
