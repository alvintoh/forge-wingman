// MergeState is the auto-merge state the endpoint serves: the owner's switch, the
// trailing rewrite rate over the merged PRs, the guideline it is shown
// against, the escaped PR that holds auto-merge off and the reason the endpoint
// gives for both. The rate is a guideline and holds nothing.
export type MergeState = {
  switch_on: boolean;
  rate_value: string;
  // Guideline is the fixed figure the rate is shown against, 20%, which blocks
  // nothing.
  guideline: string;
  // Window is how many trailing merged PRs the rate covers.
  window: number;
  effective: boolean;
  // Reason is the endpoint's own stable token for what turns auto-merge off,
  // which rateLine words: an unreadable switch, the switch off, an escaped PR,
  // no project's own choice being on, or "on".
  reason: string;
  // The listed projects whose front-end changes wait for the owner, null when unread.
  front_end_off: string[] | null;
  // RateReason is the rate's own token, which reason replaces while the switch is off or
  // a latch holds: it says whether a rate exists to show and where it sits against the
  // guideline.
  rate_reason: string;
  // EscapedPR, EscapedRepo, EscapedBy and EscapedReason name the auto-merged PR
  // that escaped the owner's reading, zero and empty while none holds.
  escaped_pr: number;
  escaped_repo: string;
  escaped_by: number;
  escaped_reason: string;
  // EscapeDays is how many days after an auto-merge a revert or a fix still counts as an escape.
  escape_days: number;
};

// ProjectMerge is auto-merge's state for one project, with MergeState's reason tokens.
export type ProjectMerge = {
  repository: string;
  effective: boolean;
  reason: string;
};

export type TrendDirection = "up" | "down" | "flat";

// Tile is one trailing window: the PRs it covers, how many it asked for (a short
// history may not reach it), its pooled rate and the rate one PR earlier. The
// endpoint serves a previous rate only for a full window, and the trend only
// beside one. Rates are fractions: 0.122 is 12.2%.
export type Tile = {
  prs: number[];
  asked: number;
  agent_lines: number;
  owner_lines: number;
  rate: string;
  rate_value: number | null;
  previous_rate_value: number | null;
  trend: TrendDirection;
};

// Point is one point of the rolling series: the merge its window ends at, which
// a PR's number names only within its repository. A window with no agent lines
// has no rate to plot.
export type Point = {
  repo: string;
  pr: number;
  merged_at: string;
  rate: string;
  rate_value: number | null;
};

// PR is one merged runner PR with its own rate and the model of each phase, or
// "unknown" for a phase that ran none or more than one.
export type PR = {
  pr: number;
  run: string;
  repo: string;
  size: string;
  title: string;
  agent_lines: number;
  owner_lines: number;
  rate: string;
  rate_value: number | null;
  merged_at: string;
  pr_url: string;
  plan_model: string;
  build_model: string;
  review_model: string;
  // trailing_10 is the rate pooled over this PR and the twenty-nine merged before it, and its value
  // beside it; both are null for a PR with fewer than a window's PRs behind it.
  trailing_10: string | null;
  trailing_10_value: number | null;
};

// OpenPR is one runner PR still open, measured as far as its head goes. A PR
// with an unmeasured commit has no rate to plot: its rate reads "unmeasured
// commit" and rate_value is null.
export type OpenPR = {
  repo: string;
  pr: number;
  url: string;
  title: string;
  opened_at: string;
  agent_lines: number;
  owner_lines: number;
  rate: string;
  rate_value: number | null;
};

// Group is the figures of one group of PRs: a size, a model or a repository's
// average. The rate is null for no PRs, the median and p90 below ten PRs.
export type Group = {
  prs: number;
  rate: string | null;
  rate_value: number | null;
  median: string | null;
  median_value: number | null;
  p90: string | null;
  p90_value: number | null;
  agent_lines: number;
  owner_lines: number;
  review_found_lines: number;
  owner_change_lines: number;
  unlabelled_lines: number;
  no_agent_lines_prs: number;
  no_agent_owner_lines: number;
};

export type SizeRow = Group & { size: string };

export type ModelRow = Group & { model: string };

// ReviewOtherArea is one specialist area and the first model listed for it.
export type ReviewOtherArea = { name: string; model: string };

// ReviewOthers names the models that review beside the main reviewer, by the
// first model listed for each: the area specialists, and the one that reads each
// build once before its findings are fixed.
export type ReviewOthers = {
  areas: ReviewOtherArea[];
  fix_review: string;
};

// ByModel is each phase's models, and the models that review beside them. A
// server that does not serve review_others leaves it out.
export type ByModel = Record<Phase, ModelRow[]> & { review_others?: ReviewOthers };

// The three phases a run's model is recorded for, in the order a run takes them.
export const PHASES = ["plan", "build", "review"] as const;

export type Phase = (typeof PHASES)[number];

export type RepoRow = {
  repo: string;
  tiles: Tile[];
  series: Point[];
  average: Group;
};

export type RewriteView = {
  tiles: Tile[];
  series: Point[];
  prs: PR[];
  // open is the runner PRs still open, oldest opened first, each measured as far
  // as its head goes.
  open: OpenPR[];
  by_size: SizeRow[];
  by_model: ByModel;
  by_repo: RepoRow[];
  // guideline is the fixed figure a chart draws the rate against: 20%, which
  // blocks nothing.
  bars: { guideline: number };
};

// RewriteScope is the repository the rewrite section is narrowed to, with how many of the
// total measured PRs are its own.
export type RewriteScope = {
  // The repository the figures are narrowed to, as the endpoint names it.
  repository: string;
  // How the page names the repository.
  name: string;
  measured: number;
  total: number;
};

// AutonomyView is what the autonomy page reads from the endpoint: the auto-merge
// state, each project's own, and the rewrite figures behind it. The last two are
// checked on their own, so a document without them still shows the state.
export type AutonomyView = {
  auto_merge: MergeState;
  auto_merge_projects?: unknown;
  rewrite?: unknown;
};
