import type {
  AutonomyView,
  Group,
  MergeState,
  ModelRow,
  OpenPR,
  PR,
  Point,
  ProjectMerge,
  RepoRow,
  RewriteView,
  SizeRow,
  Tile,
} from "./types";

/** A check that a value read off the wire holds what a field declares. */
type Check = (value: unknown) => boolean;

export const isNumber: Check = (value) => typeof value === "number";
export const isString: Check = (value) => typeof value === "string";
export const isBoolean: Check = (value) => typeof value === "boolean";
const isTimestamp: Check = (value) => typeof value === "string" && !Number.isNaN(Date.parse(value));
const isDirection: Check = (value) => value === "up" || value === "down" || value === "flat";

export function nullable(check: Check): Check {
  return (value) => value === null || check(value);
}

export function listOf(check: Check): Check {
  return (value) => Array.isArray(value) && value.every(check);
}

// shape checks a document field by field: each key the type names must be there
// and hold what the check says, and the type's own keys are what the checks are
// keyed by, so a field added to a type is a compile error here until it is read.
export function shape<T>(checks: { [K in keyof T]-?: Check }): (value: unknown) => value is T {
  const entries = Object.entries<Check>(checks);
  return (value): value is T =>
    typeof value === "object" &&
    value !== null &&
    entries.every(([key, check]) => key in value && check(Reflect.get(value, key)));
}

const isMergeStateBase = shape<Omit<MergeState, "front_end_off">>({
  switch_on: isBoolean,
  rate_value: isString,
  guideline: isString,
  window: isNumber,
  effective: isBoolean,
  reason: isString,
  rate_reason: isString,
  escaped_pr: isNumber,
  escaped_repo: isString,
  escaped_by: isNumber,
  escaped_reason: isString,
  escape_days: isNumber,
});

function isMergeState(value: unknown): value is MergeState {
  if (!isMergeStateBase(value)) {
    return false;
  }
  const off: unknown = "front_end_off" in value ? Reflect.get(value, "front_end_off") : undefined;
  return off === undefined || listOf(isString)(off);
}

const isProjectMerge = shape<ProjectMerge>({
  repository: isString,
  effective: isBoolean,
  reason: isString,
});

/** isProjectMerges narrows the endpoint's list of each project's own auto-merge state. */
export function isProjectMerges(value: unknown): value is ProjectMerge[] {
  return Array.isArray(value) && value.every(isProjectMerge);
}

const isTile = shape<Tile>({
  prs: listOf(isNumber),
  asked: isNumber,
  agent_lines: isNumber,
  owner_lines: isNumber,
  rate: isString,
  rate_value: nullable(isNumber),
  previous_rate_value: nullable(isNumber),
  trend: isDirection,
});

const isPoint = shape<Point>({
  repo: isString,
  pr: isNumber,
  merged_at: isTimestamp,
  rate: isString,
  rate_value: nullable(isNumber),
});

const isOpenPR = shape<OpenPR>({
  repo: isString,
  pr: isNumber,
  url: isString,
  title: isString,
  opened_at: isTimestamp,
  agent_lines: isNumber,
  owner_lines: isNumber,
  rate: isString,
  rate_value: nullable(isNumber),
});

const isPR = shape<PR>({
  pr: isNumber,
  run: isString,
  repo: isString,
  size: isString,
  title: isString,
  agent_lines: isNumber,
  owner_lines: isNumber,
  rate: isString,
  rate_value: nullable(isNumber),
  merged_at: isTimestamp,
  pr_url: isString,
  plan_model: isString,
  build_model: isString,
  review_model: isString,
  trailing_10: nullable(isString),
  trailing_10_value: nullable(isNumber),
});

const groupChecks: { [K in keyof Group]-?: Check } = {
  prs: isNumber,
  rate: nullable(isString),
  rate_value: nullable(isNumber),
  median: nullable(isString),
  median_value: nullable(isNumber),
  p90: nullable(isString),
  p90_value: nullable(isNumber),
  agent_lines: isNumber,
  owner_lines: isNumber,
  review_found_lines: isNumber,
  owner_change_lines: isNumber,
  unlabelled_lines: isNumber,
  no_agent_lines_prs: isNumber,
  no_agent_owner_lines: isNumber,
};

const isGroup = shape<Group>(groupChecks);

const isSizeRow = shape<SizeRow>({ ...groupChecks, size: isString });

const isModelRow = shape<ModelRow>({ ...groupChecks, model: isString });

const isRepoRow = shape<RepoRow>({
  repo: isString,
  tiles: listOf(isTile),
  series: listOf(isPoint),
  average: isGroup,
});

const isBars = shape<RewriteView["bars"]>({ guideline: isNumber });

const isByModel = shape<RewriteView["by_model"]>({
  plan: listOf(isModelRow),
  build: listOf(isModelRow),
  review: listOf(isModelRow),
});

// isRewrite narrows the rewrite figures to every field a chart or table reads.
export const isRewrite = shape<RewriteView>({
  tiles: listOf(isTile),
  series: listOf(isPoint),
  prs: listOf(isPR),
  open: listOf(isOpenPR),
  by_size: listOf(isSizeRow),
  by_model: isByModel,
  by_repo: listOf(isRepoRow),
  bars: isBars,
});

// isAutonomy narrows the endpoint's answer to the auto-merge state, which the
// page's first block reads: a document without it is of another shape and shows
// the page's error. The rewrite figures are checked apart, by isRewrite.
export function isAutonomy(body: unknown): body is AutonomyView {
  return (
    typeof body === "object" &&
    body !== null &&
    "auto_merge" in body &&
    isMergeState(body.auto_merge)
  );
}
